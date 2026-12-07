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

// ChatHooks overrides the API and the separate device enrollment in local fixtures.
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
	env        *Env
	envName    string
	workspace  string
	ompSession string
}

type chatRun struct {
	profile gateway.Profile
	service *gateway.Service
	http    http.Client
	api     string
	console string
	// workspace is the workspace ID the command must act in: --workspace,
	// resolved, or the verified Chat sign-in's own when omitted;
	// workspaceName its name when known, and signInWorkspace the workspace
	// of hep's sign-in when the selection read it.
	workspace           string
	workspaceName       string
	signInWorkspace     string
	device              bool
	deviceJoinAttempted bool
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
	Product    string `json:"product,omitempty"`
	Repository *struct {
		InstallationID string `json:"installation_id"`
		RepositoryID   string `json:"repository_id"`
		FullName       string `json:"full_name"`
		CanWrite       bool   `json:"can_write"`
		Archived       bool   `json:"archived"`
	} `json:"repository,omitempty"`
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

func chatCommand(env *Env) *cobra.Command {
	c := chatCommands{env: env}
	group := &cobra.Command{
		Use:   "chat",
		Short: "Read and post in hepos Chat repository channels",
		Long: "Chat commands act in the workspace of hep's sign-in (`hep login --env ENV`, where the person " +
			"chooses it in Accounts); --workspace is optional and takes the workspace's name or ID. To join this " +
			"terminal as a Chat device, run `hep chat device join` and let the person choose the workspace in " +
			"Accounts. To act in another workspace, run `hep workspaces list --json`, ask the person to choose " +
			"by name, and pass that name or ID with --workspace; when hep's sign-in is for another workspace, hep " +
			"says to run `hep login`, where the person chooses it in Accounts. Never ask a person to type a " +
			"workspace ID.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&c.envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	group.PersistentFlags().StringVar(&c.workspace, "workspace", "",
		"Workspace name or ID (default: the workspace of hep's sign-in; see `hep workspaces list`)")

	channels := &cobra.Command{
		Use: "channels", Short: "Find repository and product channels",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	channels.AddCommand(c.page(false))
	group.AddCommand(c.status(), channels, c.page(true), c.post(), c.open(), c.flows(), c.device())

	return group
}

// chatSelection is how a Chat command picks its workspace.
type chatSelection int

const (
	// chatPersonWorkspace: a person's command. --workspace (a name or an
	// ID) must be the workspace of hep's sign-in, else the command is refused
	// before any Chat token is minted; an omitted one is the verified Chat
	// sign-in's own.
	chatPersonWorkspace chatSelection = iota
	// chatDeviceWorkspace: a device command, which the omp extension runs
	// with its enrollment's workspace ID; a name is resolved, any workspace
	// of the person's.
	chatDeviceWorkspace
	// chatJoinWorkspace: a named device join, shown to a person: an omitted
	// --workspace is the workspace of hep's sign-in, and the workspace is
	// named, never shown by ID.
	chatJoinWorkspace
)

// newRun prepares a Chat command whose workspace selection picks.
func (c *chatCommands) newRun(ctx context.Context, cmd *cobra.Command, selection chatSelection) (*chatRun, error) {
	profile, err := lookupProfile(c.env, c.envName)
	if err != nil {
		return nil, err
	}

	r := &chatRun{profile: profile, http: http.Client{Timeout: 20 * time.Second}}

	domain := "chat.hep.dev"
	if profile.Name == "qa" {
		domain = "chat.qa.hep.dev"
	}

	r.api, r.console = "https://api."+domain, "https://app."+domain

	if hooks := c.env.Chat; hooks != nil {
		if hooks.APIURL != "" {
			r.api = hooks.APIURL
		}

		if hooks.HTTP != nil {
			r.http = *hooks.HTTP
		}
	}

	r.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	if r.service, err = newHepService(c.env, cmd, "", ""); err != nil {
		return nil, err
	}

	return r, c.selectWorkspace(ctx, r, selection)
}

// selectWorkspace sets the workspace --workspace names (an ID, or a name
// resolved through `hep workspaces list`'s source) as selection requires.
func (c *chatCommands) selectWorkspace(ctx context.Context, r *chatRun, selection chatSelection) error {
	ref := strings.TrimSpace(c.workspace)
	id := strings.ToLower(ref)
	byID := chatUUID.MatchString(id)

	switch {
	case ref == "" && selection != chatJoinWorkspace:
		return nil
	case byID && selection == chatDeviceWorkspace:
		r.workspace = id

		return nil
	}

	directory, err := newWorkspaceDirectory(c.env, r.service, r.profile)
	if err != nil {
		return err
	}

	r.signInWorkspace = directory.session.Workspace

	var entry workspaceEntry

	switch {
	case selection == chatPersonWorkspace:
		entry, err = directory.choose(ctx, ref)
	case ref == "":
		if !chatUUID.MatchString(directory.session.Workspace) {
			return exit.New(
				exit.Auth,
				"hep's sign-in for --env "+r.profile.Name+" names no workspace; run `hep login --env "+
					r.profile.Name+"` and choose the workspace in Accounts",
			)
		}

		entry = workspaceEntry{
			ID:   directory.session.Workspace,
			Name: directory.nameOf(ctx, directory.session.Workspace),
		}
	case byID:
		entry = workspaceEntry{ID: id, Name: directory.nameOf(ctx, id)}
	default:
		entry, err = directory.resolve(ctx, ref)
	}

	r.workspace, r.workspaceName = entry.ID, entry.Name

	return err
}

// workspaceLabel names the selected workspace for a person, never by its
// ID: by name when known, else as the workspace hep's sign-in is for, else
// as the one the command named.
func (r *chatRun) workspaceLabel() string {
	if r.workspace != "" && r.workspace == r.signInWorkspace && r.workspaceName == "" {
		return "the workspace hep's sign-in is for"
	}

	return r.requestedLabel()
}

// requestedLabel names the workspace the command asked for, never by its ID
// and never as the sign-in's: by name when known, else as the one the
// command named.
func (r *chatRun) requestedLabel() string {
	if r.workspaceName != "" {
		return "the workspace " + terminalText(r.workspaceName)
	}

	return "the workspace you named"
}

func (c *chatCommands) status() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Verify Chat admission to the selected workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := c.newRun(cmd.Context(), cmd, chatPersonWorkspace)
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

func (c *chatCommands) page(posts bool) *cobra.Command {
	var (
		cursor string
		limit  int
	)

	cmd := &cobra.Command{Use: "list", Short: "List readable repository and product channels"}
	if posts {
		cmd.Use, cmd.Short = "read CHANNEL", "Read one page of channel posts"
		cmd.Args = validateChatChannel
	}

	cmd.Flags().StringVar(&cursor, "cursor", "", "Continue from the previous page's next_cursor")
	cmd.Flags().IntVar(&limit, "limit", 20, "Page size (1–50)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if limit < 1 || limit > 50 || len(cursor) > 128 || cmd.Flags().Changed("cursor") && cursor == "" {
			return exit.New(exit.Usage, "use a --limit from 1 to 50 and a nonempty --cursor of at most 128 bytes")
		}

		query := url.Values{"limit": {strconv.Itoa(limit)}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}

		r, err := c.newRun(cmd.Context(), cmd, chatPersonWorkspace)
		if err != nil {
			return err
		}

		if posts {
			path := chatChannelPath(args[0])

			return chatReadPage(cmd, r, path+"/posts?"+query.Encode(), func(p chatPost) {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n%s\n", terminalText(p.ID), terminalText(p.AuthorLogin),
					terminalText(p.CreatedAt), chatTerminalBody(p.Body))
			})
		}

		return chatReadPage(cmd, r, "/channels?"+query.Encode(), func(channel chatChannel) {
			name := chatProductChannelName(channel.Product)
			if channel.Repository != nil {
				name = channel.Repository.FullName
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", terminalText(channel.ID), terminalText(name))
		})
	}

	return cmd
}

func chatReadPage[T any](cmd *cobra.Command, r *chatRun, path string, printItem func(T)) error {
	var page chatPage[T]

	_, err := r.authorized(cmd.Context(), func(token string) error {
		return r.request(cmd.Context(), token, http.MethodGet, path, nil, http.StatusOK, &page)
	})
	if err != nil {
		return err
	}

	if page.Items == nil {
		return exit.New(exit.Failure, "Chat returned no items array")
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, page)
	}

	for _, item := range page.Items {
		printItem(item)
	}

	if page.NextCursor != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Next cursor: %s\n", terminalText(page.NextCursor))
	}

	return nil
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
	// run: the retried request is a Flows run's launch, not a message.
	run bool
}

func (e *chatPostRetry) Error() string { return e.err.Error() + e.retrySuffix() }

func (e *chatPostRetry) retrySuffix() string {
	if e.run {
		return " (retry the same run with the same inputs and --request-id " + e.requestID + ")"
	}

	return " (retry the same message with --request-id " + e.requestID + ")"
}

func (e *chatPostRetry) Unwrap() error { return e.err }

// Let receipt writers report the committed request ID when stdout closes.
func catchChatReceiptSIGPIPE() func() {
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)

	return func() { signal.Stop(pipe) }
}

func (c *chatCommands) post() *cobra.Command {
	var (
		stdin     bool
		requestID string
	)

	cmd := &cobra.Command{
		Use:   "post CHANNEL [TEXT]",
		Short: "Post plain text to a repository channel",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 2 && !stdin || len(args) != 1 && stdin {
				return exit.New(exit.Usage, "provide one message argument or use --stdin")
			}

			return validateChatChannel(nil, args[:1])
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := c.newRun(cmd.Context(), cmd, chatPersonWorkspace)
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
				text = args[1]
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

			body, err := sonic.ConfigStd.Marshal(struct {
				Body      string `json:"body"`
				RequestID string `json:"request_id"`
			}{text, id})
			if err != nil {
				return err
			}

			path := chatChannelPath(args[0])

			var post chatPost

			_, err = r.authorized(cmd.Context(), func(token string) error {
				return r.request(cmd.Context(), token, http.MethodPost, path+"/posts", body, http.StatusCreated, &post)
			})
			if err != nil {
				if code := exit.CodeOf(err); code == exit.Failure || code == exit.Interrupted {
					return &chatPostRetry{err: err, requestID: id}
				}

				return err
			}

			if !chatUUID.MatchString(post.ID) {
				return exit.With(
					exit.Failure,
					fmt.Errorf("chat returned no post receipt; retry the same message with --request-id %s", id),
				)
			}

			defer catchChatReceiptSIGPIPE()()

			if jsonOutput(cmd) {
				err = printJSON(cmd, struct {
					chatPost
					RequestID string `json:"request_id"`
				}{post, id})
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Posted %s (request %s).\n", terminalText(post.ID), id)
			}

			if err != nil {
				return &chatPostRetry{
					err: exit.New(
						exit.Failure,
						"Chat post was committed, but the receipt could not be written to stdout",
					),
					requestID: id,
				}
			}

			return nil
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read the message from stdin")
	cmd.Flags().StringVar(&requestID, "request-id", "", "Reuse a UUID when retrying the same post")

	return cmd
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
			r, err := c.newRun(cmd.Context(), cmd, chatPersonWorkspace)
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

			address := r.console + path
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
		},
	}
}

// Verify the exact bearer used for the operation, including after a refresh.
// Retry only an explicit 401, and never switch sign-ins or rebuild a post.
func (r *chatRun) authorized(ctx context.Context, operation func(string) error) (chatSession, error) {
	var signIn, rejected string
	for {
		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceChat, signIn, rejected)
		if err != nil {
			return chatSession{}, err
		}

		token := minted.Access.Token

		session, err := r.verifyWorkspace(ctx, token)
		if err == nil {
			r.service.RememberWorkspaceName(r.profile, minted.Session, session.WorkspaceID, session.WorkspaceName)

			if operation != nil {
				err = operation(token)
			}
		}

		if !errors.Is(err, errChatUnauthorized) {
			return session, err
		}

		if rejected != "" {
			return session, exit.New(
				exit.Auth,
				"Chat refused the hepos sign-in; run `hep login --env "+r.profile.Name+"`",
			)
		}

		signIn, rejected = minted.Session.ID, token
	}
}

// verifyWorkspace reads the token's Chat session: its workspace must be the
// selected one; with none selected, it becomes the selected one, so a
// refreshed token cannot move the command to another workspace.
func (r *chatRun) verifyWorkspace(ctx context.Context, token string) (chatSession, error) {
	var session chatSession

	err := r.request(ctx, token, http.MethodGet, "/session", nil, http.StatusOK, &session)
	if err != nil {
		return session, err
	}

	if r.workspace == "" {
		if !chatUUID.MatchString(session.WorkspaceID) {
			return session, exit.New(exit.Failure, "Chat returned an unreadable response")
		}

		r.workspace, r.workspaceName = session.WorkspaceID, session.WorkspaceName
	}

	if session.WorkspaceID != r.workspace {
		err = exit.New(
			exit.Auth,
			"hep's Chat sign-in is for "+first(terminalText(session.WorkspaceName), "another workspace")+", not "+
				r.requestedLabel()+"; run `hep login --env "+r.profile.Name+"` and choose "+r.requestedLabel()+
				" in Accounts",
		)
	}

	return session, err
}

var errChatUnauthorized = errors.New("chat refused the access token")

func (r *chatRun) request(ctx context.Context, token, method, path string, body []byte, want int, out any) error {
	dm := r.device && strings.HasPrefix(path, "/agent-dms/")
	feed := r.device && strings.HasPrefix(path, chatDeviceFeed)
	// Device operations beyond enrollment; their idempotent creates and claim
	// replays may have committed when the response is lost.
	api := r.device && !feed && (strings.HasPrefix(path, "/devices/current/") ||
		strings.HasPrefix(path, chatDeviceChannels) || strings.HasPrefix(path, chatDeviceThreadWork))
	ambiguous := dm || api && method == http.MethodPost &&
		(want == http.StatusCreated || strings.HasSuffix(path, "/work-claim"))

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

		if ambiguous {
			return errChatAmbiguous
		}

		return exit.New(exit.Failure, "could not reach Chat")
	}
	defer res.Body.Close() //nolint:errcheck // A read-only response close cannot change the receipt already read.

	if res.StatusCode != want {
		if dm {
			return chatDMHTTPError(res)
		}

		if feed {
			return chatFeedHTTPError(res)
		}

		if api {
			return chatDeviceAPIError(res, ambiguous)
		}

		if r.device {
			return chatDeviceHTTPError(method, res.StatusCode)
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
	if r.device && !dm && !feed && !api {
		limit = 4 << 10
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil || len(data) > limit || sonic.ConfigStd.Unmarshal(data, out) != nil {
		if ambiguous {
			return errChatAmbiguous
		}

		return exit.New(exit.Failure, "Chat returned an unreadable response")
	}

	return nil
}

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
			return exit.New(exit.Conflict, "the repository is archived; its channel is read-only")
		case "post_intent_conflict":
			return exit.New(exit.Conflict, "the request ID already belongs to a different message")
		}
	}

	return exit.New(exit.Conflict, "Chat could not apply the request")
}
