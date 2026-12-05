package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	chatDeviceChannelsPath         = "/devices/channels"
	chatDeviceSessionPath          = "/devices/session"
	chatDeviceInventoryMaxResponse = 32 << 10 // Up to 50 channel summaries with full repository names, plus a cursor.
	chatNilUUID                    = "00000000-0000-0000-0000-000000000000"
)

var chatDeviceName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 _-]{0,62}[A-Za-z0-9])?$`)

func chatDeviceUUID(id string) bool {
	return id != chatNilUUID && chatUUID.MatchString(id)
}

type chatDeviceSeat struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	WorkspaceID string `json:"workspace_id"`
}

func (c *chatCommands) device() *cobra.Command {
	group := &cobra.Command{
		Use: "device", Short: "Manage this terminal's Chat device enrollment and thread attachments",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().
		StringVar(&c.ompSession, "omp-session", "", "Local omp session that owns this device enrollment")
	group.PersistentFlags().Lookup("omp-session").Hidden = true

	var (
		name     string
		codeJSON bool
	)

	join := &cobra.Command{
		Use: "join", Short: "Open Accounts to choose a workspace and join Chat",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if name == "" && !cmd.Flags().Changed("name") {
				if cmd.Flags().Changed("workspace") {
					return exit.New(exit.Usage, "choose the workspace in Accounts without passing --workspace")
				}

				return c.joinDevice(cmd, gateway.ChatDeviceLabel, codeJSON, true)
			}

			if c.ompSession != "" || !chatDeviceName.MatchString(name) {
				return exit.New(
					exit.Usage,
					"provide --name with 1–64 ASCII letters or digits, allowing internal spaces, underscores and hyphens",
				)
			}

			return c.joinDevice(cmd, name, codeJSON, false)
		},
	}
	join.Flags().StringVar(&name, "name", "", "Device label (do not include secrets or paths)")
	join.Flags().
		BoolVar(&codeJSON, "device-code-json", false, "Emit the Accounts approval URL and user code as a JSON event on stderr")
	group.AddCommand(
		join,
		c.deviceChannels(),
		c.deviceAttachment(true),
		c.deviceAttachment(false),
		c.deviceProgress(),
		&cobra.Command{
			Use: "helper-path", Short: "Print the validated absolute hep executable path for local Chat extensions",
			Args: noArgs, RunE: c.deviceHelperPath,
		},
		&cobra.Command{
			Use: "status", Short: "Check whether the local Chat device is still enrolled",
			Args: noArgs, RunE: c.deviceStatus,
		},
		&cobra.Command{
			Use: "disconnect", Short: "Revoke this Chat device and its Accounts sign-in",
			Args: noArgs, RunE: c.disconnectDevice,
		},
	)

	return group
}

func (c *chatCommands) deviceHelperPath(cmd *cobra.Command, _ []string) error {
	self, err := c.env.Executable()
	if err != nil {
		return exit.New(exit.Blocked, "could not find this hep executable")
	}

	_, path, warnings, err := gateway.HepCommand(c.env.Source, self)
	if err != nil {
		return err
	}

	warn := c.env.warnOnce(cmd.ErrOrStderr())
	for _, warning := range warnings {
		warn(warning)
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(), path)

	return err
}

func (c *chatCommands) deviceRun(cmd *cobra.Command, requireWorkspace bool) (*chatRun, error) {
	if c.workspace == chatNilUUID {
		return nil, exit.New(exit.Usage, "select a workspace explicitly with --workspace UUID")
	}

	if cmd.Flags().Changed("omp-session") && !chatDeviceUUID(c.ompSession) {
		return nil, exit.New(exit.Usage, "the local omp session ID is invalid")
	}

	r, err := c.newRun(cmd, requireWorkspace)
	if err != nil {
		return nil, err
	}

	// XDG_CONFIG_HOME and process HOME can differ for commands sharing an OS
	// keyring. The login user's home anchors both the lock and keyring markers.
	var home string
	if hooks := c.env.Chat; hooks != nil && hooks.HTTP != nil {
		home = c.env.Source["HOME"] // Local command fixture.
	} else {
		home = chatDeviceAccountHome()
	}

	if !filepath.IsAbs(home) {
		return nil, exit.New(exit.Blocked, "could not find the OS user's Chat device state directory")
	}

	r.service.Dir = filepath.Join(home, ".hep-chat-device")
	r.service.Store = credentials.New(c.env.Keyring, filepath.Join(r.service.Dir, "credentials"))

	r.profile = r.profile.ForChatDevice()
	r.device = true

	return r, nil
}

func chatDeviceAccountHome() string {
	if runtime.GOOS == "linux" {
		// The pure-Go os/user.Current falls back to process HOME when
		// /etc/passwd has no entry. Fail closed instead of switching locks.
		passwd, err := os.Open("/etc/passwd")
		if err != nil {
			return ""
		}
		defer passwd.Close() //nolint:errcheck // Read-only system account file.

		return chatDevicePasswdHome(passwd, strconv.Itoa(os.Getuid()))
	}

	account, err := user.Current()
	if err != nil {
		return ""
	}

	return account.HomeDir
}

func chatDevicePasswdHome(passwd io.Reader, uid string) string {
	lines := bufio.NewScanner(passwd)
	for lines.Scan() {
		fields := strings.SplitN(lines.Text(), ":", 7)
		if len(fields) == 7 && fields[2] == uid && filepath.IsAbs(fields[5]) {
			return fields[5]
		}
	}

	return ""
}

func (c *chatCommands) joinDevice(cmd *cobra.Command, name string, codeJSON, chooser bool) error {
	r, err := c.deviceRun(cmd, !chooser)
	if err != nil {
		return err
	}

	join := gateway.ChatDeviceJoin{
		Intent: gateway.ChatDeviceBinding{Name: name, WorkspaceID: r.workspace, LocalSession: c.ompSession},
		Show: func(code gateway.DeviceCode) {
			c.showChatDeviceApproval(cmd, r, name, code, codeJSON, chooser)
		},
		Enroll: r.enrollChatDevice,
	}
	if chooser {
		join.Verify = r.verifyChatDeviceIdentity
	}

	binding, err := r.service.JoinChatDevice(cmd.Context(), r.profile, join)
	if err != nil {
		return err
	}

	return printChatDevice(cmd, chatDeviceSeat{ID: binding.ID, Name: binding.Name, WorkspaceID: binding.WorkspaceID})
}

func (c *chatCommands) showChatDeviceApproval(
	cmd *cobra.Command, r *chatRun, name string, code gateway.DeviceCode, codeJSON, chooser bool,
) {
	var opened bool

	if chooser && c.env.OpenURL != nil {
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		opened = c.env.OpenURL(ctx, code.URL) == nil

		cancel()
	}

	if codeJSON {
		event, err := sonic.ConfigStd.Marshal(struct {
			Event    string `json:"event"`
			URL      string `json:"verification_uri"`
			UserCode string `json:"user_code"`
			Opened   bool   `json:"browser_opened,omitempty"`
		}{"chat_device_code", code.URL, code.UserCode, opened})
		if err == nil {
			fmt.Fprintln(cmd.ErrOrStderr(), string(event))
		}

		return
	}

	if chooser {
		if !opened {
			fmt.Fprintf(cmd.ErrOrStderr(), "Could not open the browser. Open this Accounts link:\n  %s\n", code.URL)
		}

		fmt.Fprintf(
			cmd.ErrOrStderr(),
			"In Accounts, confirm code %s and choose your Chat workspace. Waiting…\n",
			code.UserCode,
		)

		return
	}

	fmt.Fprintf(cmd.ErrOrStderr(),
		"To join Chat (%s) as %q, select workspace %s in Accounts, open\n  %s\nand confirm the code %s. Waiting…\n",
		r.profile.Name, name, r.workspace, code.URL, code.UserCode)
}

func (r *chatRun) verifyChatDeviceIdentity(ctx context.Context, token string) (gateway.ChatDeviceIdentity, error) {
	var identity gateway.ChatDeviceIdentity

	err := r.request(ctx, token, http.MethodGet, chatDeviceSessionPath, nil, http.StatusOK, &identity)
	if err == nil && (!chatDeviceUUID(identity.WorkspaceID) ||
		!chatDeviceUUID(identity.SessionID) || !chatDeviceUUID(identity.UserID)) {
		err = exit.New(exit.Auth, "Chat returned no verified Accounts session, workspace, and person")
	}

	return identity, err
}

func (r *chatRun) enrollChatDevice(
	ctx context.Context, token string, binding gateway.ChatDeviceBinding, resume bool, rememberSeat func(string) error,
) (string, error) {
	lookup := func() (string, error) {
		return r.lookupDeviceSeat(ctx, token, binding.Name, binding.WorkspaceID)
	}

	if expected := cmp.Or(binding.ID, binding.SeatReceiptID); expected != "" {
		id, err := lookup()
		if err == nil && id != expected {
			err = exit.New(exit.Auth, "Chat returned a different device enrollment")
		}

		return id, err
	}

	if resume || r.deviceJoinAttempted {
		id, err := lookup()
		if exit.CodeOf(err) != exit.NotFound {
			return id, err
		}
		// A matching-session 404 permits the exact same POST.
	}

	body, err := sonic.ConfigStd.Marshal(struct {
		Name        string `json:"name"`
		WorkspaceID string `json:"workspace_id"`
	}{binding.Name, binding.WorkspaceID})
	if err != nil {
		return "", err
	}

	// A signal still cancels HTTP, but lets us finish storing any seat receipt
	// the POST already returned, including on a resumed join.
	release := exit.Hold()
	defer release()

	var seat chatDeviceSeat

	err = r.request(ctx, token, http.MethodPost, "/devices", body, http.StatusOK, &seat)
	switch {
	case errors.Is(err, gateway.ErrChatDeviceUnauthorized):
		return "", err
	case errors.Is(err, gateway.ErrChatDeviceEnrollmentDenied) && !resume && !r.deviceJoinAttempted:
		return "", err
	case errors.Is(err, gateway.ErrChatDeviceEnrollmentDenied):
		// Replay denial is not evidence that an earlier POST did not commit.
		err = exit.New(exit.Auth, "Chat denied replaying the pending device enrollment")
	case err == nil && !seat.matches(binding.Name, binding.WorkspaceID) && binding.IssuerSessionID != "":
		return "", exit.New(exit.Auth, "Chat returned a different device or workspace")
	case err == nil && !seat.matches(binding.Name, binding.WorkspaceID):
		err = exit.New(exit.Auth, "Chat returned a different device or workspace")
	case err == nil && binding.IssuerSessionID == "":
		return seat.ID, nil
	case err == nil:
		// Save the POST receipt before asking Chat to confirm the active
		// seat: an interruption or an ended grant still needs this ID.
		if saveErr := rememberSeat(seat.ID); saveErr != nil {
			return "", saveErr
		}
	}

	r.deviceJoinAttempted = true

	id, lookupErr := lookup()
	if lookupErr != nil {
		return "", errors.Join(err, lookupErr)
	}

	if err == nil && id != seat.ID {
		return "", exit.New(exit.Auth, "Chat did not confirm the same active device enrollment")
	}

	return id, nil
}

func (c *chatCommands) deviceChannels() *cobra.Command {
	var (
		cursor string
		limit  int
	)

	cmd := &cobra.Command{
		Use:   "channels",
		Short: "List repository channels visible to this enrolled Chat device",
		Args:  noArgs,
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "Continue from the previous page's next_cursor")
	cmd.Flags().IntVar(&limit, "limit", 20, "Page size (1–50)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if limit < 1 || limit > 50 || len(cursor) > 128 || cmd.Flags().Changed("cursor") && cursor == "" {
			return exit.New(exit.Usage, "use a --limit from 1 to 50 and a nonempty --cursor of at most 128 bytes")
		}

		query := url.Values{"limit": {strconv.Itoa(limit)}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}

		path := chatDeviceChannelsPath + "?" + query.Encode()

		var page chatPage[chatChannel]

		err := c.withDevice(cmd, func(r *chatRun, token string, _ chatDeviceSeat) error {
			return r.request(cmd.Context(), token, http.MethodGet, path, nil, http.StatusOK, &page)
		})
		if err != nil {
			return err
		}

		return printChatPage(cmd, page, func(channel chatChannel) {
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

func (c *chatCommands) deviceAttachment(attach bool) *cobra.Command {
	var attachment, parent, device string

	method, verb, relation := http.MethodDelete, "Detached", "from"
	cmd := &cobra.Command{
		Use:   "detach CHANNEL THREAD --attachment UUID",
		Short: "Detach this device's attachment from a Chat thread",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 2 {
				return exit.New(exit.Usage, "provide the channel and thread root UUIDs")
			}

			return nil
		},
	}

	if attach {
		method, verb, relation = http.MethodPut, "Attached", "to"
		cmd.Use = "attach CHANNEL THREAD --attachment UUID --device-id UUID [--parent UUID]"
		cmd.Short = "Attach an explicit session reference to an existing Chat thread"
		cmd.Flags().StringVar(&parent, "parent", "", "Parent attachment UUID (optional)")
		cmd.Flags().StringVar(&device, "device-id", "", "Confirmed device ID from device status (required)")
	}

	cmd.Flags().StringVar(&attachment, "attachment", "", "Session attachment UUID (required)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		receipt := struct {
			WorkspaceID  string `json:"workspace_id"`
			ChannelID    string `json:"channel_id"`
			ThreadID     string `json:"thread_id"`
			AttachmentID string `json:"attachment_id"`
		}{
			ChannelID:    strings.ToLower(args[0]),
			ThreadID:     strings.ToLower(args[1]),
			AttachmentID: strings.ToLower(attachment),
		}
		if !chatDeviceUUID(receipt.ChannelID) || !chatDeviceUUID(receipt.ThreadID) {
			return exit.New(exit.Usage, "provide the channel and thread root UUIDs")
		}

		if !chatDeviceUUID(receipt.AttachmentID) {
			return exit.New(exit.Usage, "provide --attachment UUID")
		}

		var body []byte

		expectedDevice := strings.ToLower(device)

		if attach {
			if !chatDeviceUUID(expectedDevice) {
				return exit.New(exit.Usage, "provide --device-id UUID from `hep chat device status`")
			}

			parentID := strings.ToLower(parent)
			if cmd.Flags().Changed("parent") && !chatDeviceUUID(parentID) {
				return exit.New(exit.Usage, "--parent must be an attachment UUID")
			}

			var err error

			body, err = sonic.ConfigStd.Marshal(struct {
				ParentID string `json:"parent_attachment_id,omitempty"`
			}{parentID})
			if err != nil {
				return err
			}
		}

		path := chatDeviceChannelsPath + "/" + receipt.ChannelID + "/threads/" + receipt.ThreadID +
			"/attachments/" + receipt.AttachmentID

		err := c.withDevice(cmd, func(r *chatRun, token string, seat chatDeviceSeat) error {
			if attach && !strings.EqualFold(seat.ID, expectedDevice) {
				return exit.New(
					exit.Auth,
					"the Chat device enrollment changed; confirm the current device before attaching",
				)
			}

			receipt.WorkspaceID = r.workspace

			return r.request(cmd.Context(), token, method, path, body, http.StatusNoContent, nil)
		})
		if err != nil {
			return err
		}

		if jsonOutput(cmd) {
			return printJSON(cmd, receipt)
		}

		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s Chat thread %s in channel %s (workspace %s).\n",
			verb, receipt.AttachmentID, relation, receipt.ThreadID, receipt.ChannelID, receipt.WorkspaceID)

		return err
	}

	return cmd
}

func (c *chatCommands) deviceStatus(cmd *cobra.Command, _ []string) error {
	var seat chatDeviceSeat

	err := c.withDeviceInWorkspace(cmd, true, func(r *chatRun, token string, expected chatDeviceSeat) error {
		if err := r.request(
			cmd.Context(),
			token,
			http.MethodGet,
			"/devices/current",
			nil,
			http.StatusOK,
			&seat,
		); err != nil {
			return err
		}

		if seat != expected {
			return exit.New(exit.Auth, "Chat returned a different device or workspace")
		}

		return nil
	})
	if err != nil {
		return err
	}

	return printChatDevice(cmd, seat)
}

func (c *chatCommands) withDevice(cmd *cobra.Command, run func(*chatRun, string, chatDeviceSeat) error) error {
	return c.withDeviceInWorkspace(cmd, false, run)
}

func (c *chatCommands) withDeviceInWorkspace(
	cmd *cobra.Command, statusOnly bool, run func(*chatRun, string, chatDeviceSeat) error,
) error {
	r, err := c.deviceRun(cmd, !statusOnly || cmd.Flags().Changed("workspace"))
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	session, _, err := r.service.LoadSession(r.profile)
	if err != nil {
		return err
	}

	if session == nil {
		return exit.New(exit.Auth, "no local Chat device enrollment; run `hep chat device join`")
	}

	binding := session.ChatDevice
	// A standalone status check may inspect the OS user's enrollment but
	// neither an unscoped caller nor a different session may use its seat.
	if (!statusOnly || c.ompSession != "") && binding.LocalSession != c.ompSession {
		return exit.New(exit.Auth, "the Chat device is not enrolled for this session")
	}

	if r.workspace != "" && binding.WorkspaceID != r.workspace {
		return exit.New(exit.Auth, "the local Chat device does not match --workspace")
	}

	if binding.Revoked {
		return exit.New(exit.Auth, "the Chat device is revoked; finish `hep chat device disconnect`")
	}

	if binding.ID == "" {
		return exit.New(exit.Auth, "Chat device join is pending; retry the original join")
	}

	var rejected string
	for {
		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceChatDevice, session.ID, rejected)
		if err != nil {
			return err
		}

		binding := minted.Session.ChatDevice
		if binding.Revoked {
			return exit.New(exit.Auth, "the Chat device is revoked; finish `hep chat device disconnect`")
		}

		token := minted.Access.Token

		err = binding.CheckIdentity(ctx, token, r.verifyChatDeviceIdentity)
		if err == nil {
			err = run(r, token, chatDeviceSeat{ID: binding.ID, Name: binding.Name, WorkspaceID: binding.WorkspaceID})
		}

		if rejected == "" && errors.Is(err, gateway.ErrChatDeviceUnauthorized) {
			rejected = token
			continue
		}

		return err
	}
}

func (c *chatCommands) disconnectDevice(cmd *cobra.Command, _ []string) error {
	if cmd.Flags().Changed("omp-session") {
		return exit.New(exit.Usage, "disconnect from the terminal without an omp session")
	}

	r, err := c.deviceRun(cmd, cmd.Flags().Changed("workspace"))
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	disconnected, err := r.service.DisconnectChatDevice(ctx, r.profile, r.workspace, r.verifyChatDeviceIdentity,
		func(token, name, workspace string) (string, error) {
			return r.lookupDeviceSeat(ctx, token, name, workspace)
		}, func(token, id string) error {
			return r.revokeDeviceSeat(ctx, token, id)
		}, func(id, workspace string) error {
			person, err := c.newRun(cmd, false)
			if err != nil {
				return err
			}

			person.workspace = workspace
			_, err = person.authorized(ctx, func(token string) error {
				err := r.revokeDeviceSeat(ctx, token, id)
				if errors.Is(err, gateway.ErrChatDeviceUnauthorized) {
					return errChatUnauthorized
				}

				return err
			})

			return err
		})
	if err != nil {
		return exit.With(
			exit.CodeOf(err),
			fmt.Errorf(
				"disconnect incomplete; when Chat and Accounts are reachable, retry `hep chat device disconnect`: %w",
				err,
			),
		)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Disconnected bool `json:"disconnected"`
		}{disconnected})
	}

	if disconnected {
		fmt.Fprintln(cmd.OutOrStdout(), "Revoked the Chat device and its Accounts sign-in.")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "No local Chat device enrollment to disconnect.")
	}

	return nil
}

func (seat chatDeviceSeat) matches(name, workspace string) bool {
	return seat.WorkspaceID == workspace && seat.Name == name && chatDeviceUUID(seat.ID)
}

func (r *chatRun) lookupDeviceSeat(ctx context.Context, token, name, workspace string) (string, error) {
	var seat chatDeviceSeat
	if err := r.request(ctx, token, http.MethodGet, "/devices/current", nil, http.StatusOK, &seat); err != nil {
		return "", err
	}

	if !seat.matches(name, workspace) {
		return "", exit.New(exit.Auth, "Chat returned a different device or workspace")
	}

	return seat.ID, nil
}

func (r *chatRun) revokeDeviceSeat(ctx context.Context, token, id string) error {
	if !chatUUID.MatchString(id) {
		return exit.New(exit.Auth, "the local Chat device ID is invalid; revoke it in Chat and Accounts")
	}

	return r.request(ctx, token, http.MethodDelete, "/devices/"+id, nil, http.StatusNoContent, nil)
}

func printChatDevice(cmd *cobra.Command, seat chatDeviceSeat) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, seat)
	}

	fmt.Fprintf(
		cmd.OutOrStdout(),
		"Chat device %s (%s) is joined to workspace %s.\n",
		seat.Name,
		seat.ID,
		seat.WorkspaceID,
	)

	return nil
}

func chatDeviceHTTPError(method, path string, status int) error {
	switch status {
	case http.StatusUnauthorized:
		return gateway.ErrChatDeviceUnauthorized
	case http.StatusForbidden:
		if method == http.MethodPost && path == "/devices" {
			return gateway.ErrChatDeviceEnrollmentDenied
		}

		return gateway.ErrChatDeviceForbidden
	case http.StatusNotFound:
		if path == chatDeviceSessionPath {
			return exit.New(exit.Failure, "Chat could not verify the Accounts device session")
		}

		if strings.HasPrefix(path, chatDeviceChannelsPath+"/") {
			return exit.New(exit.NotFound, "the Chat device or requested thread attachment is unavailable")
		}

		return exit.New(exit.NotFound, "the Chat device is missing or revoked")
	case http.StatusBadRequest:
		if route, _, _ := strings.Cut(path, "?"); route == chatDeviceChannelsPath {
			return exit.New(exit.Usage, "Chat rejected the inventory cursor; restart pagination without --cursor")
		}

		if strings.HasSuffix(path, "/progress") {
			return exit.New(exit.Usage, "Chat rejected the progress note request")
		}

		if strings.HasPrefix(path, chatDeviceChannelsPath+"/") {
			return exit.New(exit.Usage, "Chat rejected the thread attachment request")
		}

		return exit.New(exit.Usage, "Chat rejected the device label or workspace")
	case http.StatusConflict:
		if strings.HasSuffix(path, "/progress") {
			return exit.New(exit.Conflict, "Chat could not share progress in the requested scope with this request ID")
		}

		if strings.HasPrefix(path, chatDeviceChannelsPath+"/") {
			return exit.New(exit.Conflict, "Chat could not apply this thread attachment in the requested scope")
		}

		return exit.New(exit.Conflict, "Chat could not apply this device enrollment")
	default:
		return exit.With(exit.Failure, fmt.Errorf("chat device request returned HTTP %d", status))
	}
}
