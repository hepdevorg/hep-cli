package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// ChatHooks overrides the API, issuer and device polling in local command fixtures.
type ChatHooks struct {
	APIURL string
	Issuer string
	HTTP   *http.Client
	Now    func() time.Time
	Sleep  func(context.Context, time.Duration) error
}

const (
	chatMaxResponse = 4 << 20 // A page can contain 50 JSON-escaped messages.
	chatMaxText     = 10000
)

var chatUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type chatCommands struct {
	env       *Env
	envName   string
	workspace string
}

type chatRun struct {
	profile      gateway.Profile
	service      *gateway.Service
	http         http.Client
	api          string
	console      string
	workspace    string
	device       bool
	pinnedSignIn *string // Set only for a long-running person session.
}

type chatSession struct {
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
	UserID        string `json:"user_id"`
	Role          string `json:"role"`
	MayLink       bool   `json:"may_link"`
}

type chatChannel struct {
	ID         string `json:"id"`
	CanManage  bool   `json:"can_manage"`
	Repository struct {
		InstallationID string `json:"installation_id"`
		RepositoryID   string `json:"repository_id"`
		FullName       string `json:"full_name"`
		CanWrite       bool   `json:"can_write"`
		Archived       bool   `json:"archived"`
	} `json:"repository"`
}

type chatPost struct {
	ID          string `json:"id"`
	Body        string `json:"body"`
	AuthorLogin string `json:"author_login"`
	CreatedAt   string `json:"created_at"`
}

type chatPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	LiveCursor string `json:"live_cursor,omitempty"`
}

type chatThreadReply struct {
	chatPost
	DeviceName string `json:"device_name,omitempty"`
}

type chatThreadPage struct {
	Root chatPost `json:"root"`
	chatPage[chatThreadReply]
}

func chatCommand(env *Env) *cobra.Command {
	c := chatCommands{env: env}
	group := &cobra.Command{
		Use:   "chat",
		Short: "Read and post in hepos Chat repository channels",
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&c.envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	group.PersistentFlags().
		StringVar(&c.workspace, "workspace", "", "Selected Accounts workspace UUID (required for Chat requests)")

	channels := &cobra.Command{
		Use: "channels", Short: "Find repository channels",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	channels.AddCommand(c.page(false))
	group.AddCommand(
		c.login(),
		c.status(),
		c.disconnect(),
		channels,
		c.page(true),
		c.tui(),
		c.post(false),
		c.open(),
		c.thread(),
		c.device(),
	)

	return group
}

func (c *chatCommands) newRun(cmd *cobra.Command, requireWorkspace bool) (*chatRun, error) {
	workspace := strings.ToLower(c.workspace)
	if (requireWorkspace || workspace != "") && !chatUUID.MatchString(workspace) {
		return nil, exit.New(exit.Usage, "select a workspace explicitly with --workspace UUID")
	}

	profile, err := gateway.LookupProfile(c.envName)
	if err != nil {
		return nil, exit.With(exit.Usage, err)
	}

	r := &chatRun{profile: profile.ForChat(), workspace: workspace, http: http.Client{Timeout: 20 * time.Second}}

	domain := "chat.hep.dev"
	if profile.Name == "qa" {
		domain = "chat.qa.hep.dev"
	}

	r.api, r.console = "https://api."+domain, "https://app."+domain

	if hooks := c.env.Chat; hooks != nil {
		if hooks.APIURL != "" {
			r.api = hooks.APIURL
		}

		if hooks.Issuer != "" {
			r.profile.Issuer = hooks.Issuer
		}

		if hooks.HTTP != nil {
			r.http = *hooks.HTTP
		}

		r.service, err = productSessionService(c.env, cmd, hooks.HTTP, hooks.Now, hooks.Sleep)
	} else {
		r.service, err = productSessionService(c.env, cmd, nil, nil, nil)
	}

	r.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return r, err
}

func (c *chatCommands) login() *cobra.Command {
	return &cobra.Command{
		Use:   "login",
		Short: "Sign in to Chat with Accounts device OAuth",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			var session chatSession

			signedIn, err := r.service.SignInVerified(cmd.Context(), r.profile, func(code gateway.DeviceCode) {
				fmt.Fprintf(
					cmd.ErrOrStderr(),
					"To sign hep in to Chat (%s), select workspace %s, open\n  %s\nand confirm the code %s. Waiting…\n",
					r.profile.Name,
					r.workspace,
					code.URL,
					code.UserCode,
				)
			}, func(ctx context.Context, token string) error {
				var err error

				session, err = r.verifyWorkspace(ctx, token)

				return err
			})
			if err != nil {
				return err
			}

			if signedIn.RevokeErr != nil {
				fmt.Fprintln(
					cmd.ErrOrStderr(),
					"hep: the issuer did not confirm signing out the earlier Chat sign-in; retry with `hep chat disconnect`.",
				)
			}

			return chatPrintSession(cmd, r, session)
		},
	}
}

func (c *chatCommands) disconnect() *cobra.Command {
	return &cobra.Command{
		Use:   "disconnect",
		Short: "Revoke and remove the local Chat sign-in for this environment",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("workspace") {
				return exit.New(exit.Usage, "disconnect signs out the Chat sign-in for --env; omit --workspace")
			}

			r, err := c.newRun(cmd, false)
			if err != nil {
				return err
			}

			signedOut, err := r.service.SignOut(cmd.Context(), r.profile)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, struct {
					Env       string `json:"env"`
					SignedOut bool   `json:"signed_out"`
				}{r.profile.Name, signedOut})
			}

			if signedOut {
				fmt.Fprintf(cmd.OutOrStdout(), "Signed hep out of Chat (%s).\n", r.profile.Name)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "hep was not signed in to Chat (%s).\n", r.profile.Name)
			}

			return nil
		},
	}
}

func (c *chatCommands) status() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Verify Chat admission to the selected workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			session, err := r.authorized(cmd.Context(), nil)
			if err != nil {
				return err
			}

			return chatPrintSession(cmd, r, session)
		},
	}
}

func chatPrintSession(cmd *cobra.Command, r *chatRun, session chatSession) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			chatSession
			Env      string `json:"env"`
			SignedIn bool   `json:"signed_in"`
		}{session, r.profile.Name, true})
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Signed in to Chat (%s): %s (%s), %s.\n", r.profile.Name,
		terminalText(session.WorkspaceName), r.workspace, terminalText(session.Role))

	return nil
}

func validateChatChannel(_ *cobra.Command, args []string) error {
	if len(args) != 1 || !chatUUID.MatchString(strings.ToLower(args[0])) {
		return exit.New(exit.Usage, "specify a channel UUID from `hep chat channels list`")
	}

	return nil
}

func chatChannelPath(channel string) string { return "/channels/" + strings.ToLower(channel) }

func validateChatThread(_ *cobra.Command, args []string) error {
	if len(args) != 2 {
		return exit.New(exit.Usage, "specify a channel UUID and a thread root post UUID")
	}

	if err := validateChatChannel(nil, args[:1]); err != nil {
		return err
	}

	if !chatUUID.MatchString(strings.ToLower(args[1])) {
		return exit.New(exit.Usage, "specify a thread root post UUID from `hep chat read CHANNEL`")
	}

	return nil
}

func chatThreadPath(channel, root string) string {
	return chatChannelPath(channel) + "/threads/" + strings.ToLower(root)
}

type chatPagination struct {
	cursor string
	limit  int
}

func (p *chatPagination) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&p.cursor, "cursor", "", "Continue from the previous page's next_cursor")
	cmd.Flags().IntVar(&p.limit, "limit", 20, "Page size (1–50)")
}

func (p *chatPagination) query(cmd *cobra.Command) (string, error) {
	if p.limit < 1 || p.limit > 50 || len(p.cursor) > 128 || cmd.Flags().Changed("cursor") && p.cursor == "" {
		return "", exit.New(exit.Usage, "use a --limit from 1 to 50 and a nonempty --cursor of at most 128 bytes")
	}

	return chatPageQuery(p.limit, p.cursor), nil
}

func chatPageQuery(limit int, cursor string) string {
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		query.Set("cursor", cursor)
	}

	return query.Encode()
}

func (c *chatCommands) page(posts bool) *cobra.Command {
	var page chatPagination

	cmd := &cobra.Command{Use: "list", Short: "List readable repository channels"}
	if posts {
		cmd.Use, cmd.Short = "read CHANNEL", "Read one page of channel posts"
		cmd.Args = validateChatChannel
	}

	page.flags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		query, err := page.query(cmd)
		if err != nil {
			return err
		}

		r, err := c.newRun(cmd, true)
		if err != nil {
			return err
		}

		if posts {
			path := chatChannelPath(args[0])

			return chatReadPage(cmd, r, path+"/posts?"+query, func(p chatPost) {
				printChatPost(cmd.OutOrStdout(), p, "")
			})
		}

		return chatReadPage(cmd, r, "/channels?"+query, func(channel chatChannel) {
			fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s\t%s\n",
				terminalText(channel.ID),
				terminalText(channel.Repository.FullName),
			)
		})
	}

	return cmd
}

func chatReadPage[T any](cmd *cobra.Command, r *chatRun, path string, printItem func(T)) error {
	page, err := chatFetchPage[T](cmd.Context(), r, path)
	if err != nil {
		return err
	}

	return printChatPage(cmd, page, printItem)
}

func chatFetchPage[T any](ctx context.Context, r *chatRun, path string) (chatPage[T], error) {
	var page chatPage[T]

	_, err := r.authorized(ctx, func(token string) error {
		return r.request(ctx, token, http.MethodGet, path, nil, http.StatusOK, &page)
	})

	return page, err
}

func printChatPage[T any](cmd *cobra.Command, page chatPage[T], printItem func(T)) error {
	if page.Items == nil {
		return exit.New(exit.Failure, "Chat returned no items array")
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, page)
	}

	printChatPageText(cmd, page, printItem)

	return nil
}

func printChatPageText[T any](cmd *cobra.Command, page chatPage[T], printItem func(T)) {
	for _, item := range page.Items {
		printItem(item)
	}

	if page.NextCursor != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Next cursor: %s\n", terminalText(page.NextCursor))
	}
}

func printChatPost(w io.Writer, post chatPost, deviceName string) {
	actor := terminalText(post.AuthorLogin)
	if deviceName != "" {
		actor = terminalText(deviceName) + " (local agent; shared by " + actor + ")"
	}

	fmt.Fprintf(w, "%s\t%s\t%s\n%s\n", terminalText(post.ID), actor,
		terminalText(post.CreatedAt), chatTerminalBody(post.Body))
}

func (c *chatCommands) thread() *cobra.Command {
	group := &cobra.Command{
		Use: "thread", Short: "Read, reply to, or open a repository channel thread",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(c.threadRead(), c.post(true), c.threadOpen())

	return group
}

func (c *chatCommands) threadRead() *cobra.Command {
	var page chatPagination

	cmd := &cobra.Command{
		Use:   "read CHANNEL THREAD",
		Short: "Read the thread root and one page of replies",
		Args:  validateChatThread,
		RunE: func(cmd *cobra.Command, args []string) error {
			query, err := page.query(cmd)
			if err != nil {
				return err
			}

			r, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			thread, err := r.readThread(cmd.Context(), args[0], args[1], query)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, thread)
			}

			w := cmd.OutOrStdout()
			printChatPost(w, thread.Root, "")
			printChatPageText(cmd, thread.chatPage, func(reply chatThreadReply) {
				printChatPost(w, reply.chatPost, reply.DeviceName)
			})

			return nil
		},
	}
	page.flags(cmd)

	return cmd
}

func (r *chatRun) readThread(ctx context.Context, channel, root, query string) (chatThreadPage, error) {
	var thread chatThreadPage

	path := chatThreadPath(channel, root) + "?" + query

	_, err := r.authorized(ctx, func(token string) error {
		return r.request(ctx, token, http.MethodGet, path, nil, http.StatusOK, &thread)
	})
	if err != nil {
		return chatThreadPage{}, err
	}

	if thread.Root.ID != strings.ToLower(root) {
		return chatThreadPage{}, exit.New(exit.Failure, "Chat returned a different thread root")
	}

	if thread.Items == nil {
		return chatThreadPage{}, exit.New(exit.Failure, "Chat returned no items array")
	}

	return thread, nil
}

func chatTerminalBody(body string) string {
	var out strings.Builder
	for line := range strings.SplitSeq(body, "\n") {
		if out.Len() != 0 {
			out.WriteByte('\n')
		}

		out.WriteString("> ")
		out.WriteString(terminalText(line))
	}

	return out.String()
}

type chatPostRetry struct {
	err       error
	requestID string
	progress  bool
}

func (e *chatPostRetry) Error() string { return e.err.Error() + e.retrySuffix() }

func (e *chatPostRetry) retrySuffix() string {
	if e.progress {
		return " (retry the same stdin note and attachment with --request-id " + e.requestID + ")"
	}

	return " (retry the same message with --request-id " + e.requestID + ")"
}

func (e *chatPostRetry) Unwrap() error { return e.err }

func (c *chatCommands) post(reply bool) *cobra.Command {
	var (
		stdin     bool
		requestID string
	)

	use, short, kind, success := "post CHANNEL [TEXT]", "Post plain text to a repository channel", "post", "Posted"
	targetArgs := 1
	validate := validateChatChannel

	if reply {
		use, short, kind, success = "reply CHANNEL THREAD [TEXT]", "Reply to a thread with plain text", "reply", "Posted reply"
		targetArgs, validate = 2, validateChatThread
	}

	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != targetArgs+1 && !stdin || len(args) != targetArgs && stdin {
				return exit.New(exit.Usage, "provide one message argument or use --stdin")
			}

			return validate(cmd, args[:targetArgs])
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			var text string

			if stdin {
				data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), chatMaxText*utf8.UTFMax+1))
				if err != nil {
					return exit.New(exit.Failure, "could not read Chat message from stdin")
				}

				text = string(data)
			} else {
				text = args[targetArgs]
			}

			if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > chatMaxText {
				return exit.New(
					exit.Usage,
					"a Chat message needs 1–10000 characters of valid UTF-8 and cannot be blank",
				)
			}

			id := strings.ToLower(requestID)
			if cmd.Flags().Changed("request-id") {
				if !chatUUID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
					return exit.New(exit.Usage, "--request-id must be a nonzero UUID")
				}
			} else {
				id = newChatRequestID()
			}

			body, err := chatTextPayload(text, id)
			if err != nil {
				return err
			}

			path := chatChannelPath(args[0]) + "/posts"
			if reply {
				path = chatThreadPath(args[0], args[1])
			}

			post, err := r.sendChatText(cmd.Context(), path, body)
			if err != nil {
				if code := exit.CodeOf(err); code == exit.Failure || code == exit.Interrupted {
					return &chatPostRetry{err: err, requestID: id}
				}

				return err
			}

			if !chatUUID.MatchString(post.ID) {
				return exit.With(
					exit.Failure,
					fmt.Errorf("chat returned no %s receipt; retry the same message with --request-id %s", kind, id),
				)
			}

			// With the default SIGPIPE action Go exits on a broken stdout
			// pipe before Write can return EPIPE and report the receipt ID.
			pipe := make(chan os.Signal, 1)

			signal.Notify(pipe, syscall.SIGPIPE)
			defer signal.Stop(pipe)

			if jsonOutput(cmd) {
				err = printJSON(cmd, struct {
					chatPost
					RequestID string `json:"request_id"`
				}{post, id})
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s (request %s).\n", success, post.ID, id)
			}

			if err != nil {
				return &chatPostRetry{
					err: exit.New(
						exit.Failure,
						"Chat "+kind+" was committed, but the receipt could not be written to stdout",
					),
					requestID: id,
				}
			}

			return nil
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read the message from stdin")
	cmd.Flags().StringVar(&requestID, "request-id", "", "Reuse a UUID when retrying the same "+kind)

	return cmd
}

func chatTextPayload(text, id string) ([]byte, error) {
	return sonic.ConfigStd.Marshal(struct {
		Body      string `json:"body"`
		RequestID string `json:"request_id"`
	}{text, id})
}

func (r *chatRun) sendChatText(ctx context.Context, path string, body []byte) (chatPost, error) {
	var post chatPost

	_, err := r.authorized(ctx, func(token string) error {
		return r.request(ctx, token, http.MethodPost, path, body, http.StatusCreated, &post)
	})

	return post, err
}

func newChatRequestID() string {
	var id [16]byte
	rand.Read(id[:]) // crypto/rand.Read either fills the buffer or terminates the process.
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func (c *chatCommands) open() *cobra.Command {
	return &cobra.Command{
		Use:   "open CHANNEL",
		Short: "Open a readable repository channel in your browser",
		Args:  validateChatChannel,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			path := chatChannelPath(args[0])

			var channel chatChannel

			_, err = r.authorized(cmd.Context(), func(token string) error {
				return r.request(cmd.Context(), token, http.MethodGet, path, nil, http.StatusOK, &channel)
			})
			if err != nil {
				return err
			}

			if channel.ID != strings.ToLower(args[0]) {
				return exit.New(exit.Failure, "Chat returned a different channel")
			}

			return c.openChatURL(cmd, r.console+path)
		},
	}
}

func (c *chatCommands) threadOpen() *cobra.Command {
	return &cobra.Command{
		Use:   "open CHANNEL THREAD",
		Short: "Open a readable thread in your browser",
		Args:  validateChatThread,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			thread, err := r.readThread(cmd.Context(), args[0], args[1], "limit=1")
			if err != nil {
				return err
			}

			return c.openChatURL(cmd, r.console+chatChannelPath(args[0])+"?thread="+thread.Root.ID)
		},
	}
}

func (c *chatCommands) openChatURL(cmd *cobra.Command, address string) error {
	if c.env.OpenURL == nil || c.env.OpenURL(cmd.Context(), address) != nil {
		return exit.New(exit.Failure, "could not open the browser; the address is "+address)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			URL string `json:"url"`
		}{address})
	}

	fmt.Fprintln(cmd.OutOrStdout(), "Opened "+address)

	return nil
}

// Verify the exact bearer used for the operation, including after a refresh.
// Retry only an explicit 401, and never switch sign-ins or rebuild a post.
func (r *chatRun) authorized(ctx context.Context, operation func(string) error) (chatSession, error) {
	var signIn, rejected string
	if r.pinnedSignIn != nil {
		signIn = *r.pinnedSignIn
	}

	for {
		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceChat, signIn, rejected)
		if err != nil {
			return chatSession{}, err
		}

		token := minted.Access.Token

		session, err := r.verifyWorkspace(ctx, token)
		if err == nil && r.pinnedSignIn != nil {
			*r.pinnedSignIn = minted.Session.ID
		}

		if err == nil && operation != nil {
			err = operation(token)
		}

		if rejected != "" || !errors.Is(err, errChatUnauthorized) {
			return session, err
		}

		signIn, rejected = minted.Session.ID, token
	}
}

func (r *chatRun) verifyWorkspace(ctx context.Context, token string) (chatSession, error) {
	var session chatSession

	err := r.request(ctx, token, http.MethodGet, "/session", nil, http.StatusOK, &session)
	if err == nil && session.WorkspaceID != r.workspace {
		err = exit.New(
			exit.Auth,
			"the Chat sign-in is not for --workspace; sign in again and select that workspace in Accounts",
		)
	}

	return session, err
}

var errChatUnauthorized = exit.New(exit.Auth, "Chat refused the sign-in; run `hep chat login` again")

func (r *chatRun) request(ctx context.Context, token, method, path string, body []byte, want int, out any) error {
	return r.requestWithOptionalBody(ctx, token, method, path, body, want, out, false)
}

func (r *chatRun) requestWithOptionalBody(
	ctx context.Context, token, method, path string, body []byte, want int, out any, emptyOK bool,
) error {
	req, err := http.NewRequestWithContext(ctx, method, r.api+"/v1"+path, bytes.NewReader(body))
	if err != nil {
		return exit.New(exit.Failure, "could not prepare Chat request")
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := r.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return exit.New(exit.Failure, "could not reach Chat")
	}
	defer res.Body.Close() //nolint:errcheck // A read-only response close cannot change the receipt already read.

	if emptyOK && res.StatusCode == http.StatusNoContent {
		return errChatNoTask
	}

	if res.StatusCode != want {
		if r.device {
			return chatDeviceHTTPError(method, path, res.StatusCode)
		}

		switch res.StatusCode {
		case http.StatusUnauthorized:
			return errChatUnauthorized
		case http.StatusForbidden:
			return exit.New(exit.Auth, "Chat denied access to the workspace or channel")
		case http.StatusNotFound:
			return exit.New(exit.NotFound, "the requested Chat resource is unavailable")
		case http.StatusBadRequest:
			return exit.New(exit.Usage, "Chat rejected the request; check the channel, message or cursor")
		case http.StatusConflict:
			return chatConflict(res.Body, r.console)
		case http.StatusTooManyRequests:
			return exit.New(exit.Failure, "Chat is rate limited; retry later")
		default:
			if res.StatusCode >= 300 && res.StatusCode < 400 {
				return exit.New(exit.Failure, "Chat redirects are not allowed")
			}

			return exit.With(exit.Failure, fmt.Errorf("chat returned HTTP %d", res.StatusCode))
		}
	}

	if out == nil {
		return nil
	}

	limit := chatMaxResponse

	if r.device {
		route, _, _ := strings.Cut(path, "?")
		switch {
		case method == http.MethodGet && route == chatDeviceChannelsPath:
			limit = chatDeviceInventoryMaxResponse
		case strings.HasSuffix(route, "/progress"):
			limit = 8 << 10 // Up to 1000 Unicode code points, plus receipt fields.
		case strings.HasSuffix(route, "/tasks/claim"):
			limit = 16 << 10 // Escaped instruction plus the claim envelope.
		default:
			limit = 4 << 10
		}
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil || len(data) > limit || sonic.ConfigStd.Unmarshal(data, out) != nil {
		return exit.New(exit.Failure, "Chat returned an unreadable response")
	}

	return nil
}

var errChatArchived = exit.New(exit.Conflict, "the repository is archived; its channel is read-only")

// Never reflect backend problem text into logs or the terminal.
func chatConflict(body io.Reader, console string) error {
	const limit = 8 << 10

	var problem struct {
		Code string `json:"code"`
	}

	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err == nil && len(data) <= limit && sonic.ConfigStd.Unmarshal(data, &problem) == nil {
		switch problem.Code {
		case "github_connection_required":
			return exit.New(exit.Conflict, "connect or reconnect GitHub in "+console)
		case "github_identity_conflict":
			return exit.New(
				exit.Conflict,
				"Chat could not match the linked GitHub identity; check the connection in "+console,
			)
		case "channel_archived":
			return errChatArchived
		case "post_intent_conflict":
			return exit.New(exit.Conflict, "the request ID already belongs to a different message")
		}
	}

	return exit.New(exit.Conflict, "Chat could not apply the request")
}
