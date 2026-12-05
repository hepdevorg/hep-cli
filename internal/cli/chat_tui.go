package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (c *chatCommands) tui() *cobra.Command {
	return &cobra.Command{
		Use:   "tui",
		Short: "Browse repository channels and send messages from your terminal",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if jsonOutput(cmd) {
				return exit.New(exit.Usage, "hep chat tui does not support --json")
			}

			stderr := chatTUIDiagnosticWriter(cmd.ErrOrStderr())
			cmd.SetErr(stderr)

			run, err := c.newRun(cmd, true)
			if err != nil {
				return err
			}

			terminal, err := openChatTerminal(c.env.Source.Get("TERM"), cmd.InOrStdin(), cmd.OutOrStdout())
			if err != nil {
				return err
			}

			// The request worker may warn while the terminal is restoring its
			// flags. Output only from the terminal owner, after the worker ends.
			var warnings strings.Builder

			run.service.Warn = c.env.warnOnce(&warnings)

			run.pinnedSignIn = new(string)
			app := &chatTUI{run: run, done: make(chan func(), 1), drafts: make(map[chatTUIDestination]*chatTUIDraft)}

			err = app.interact(cmd.Context(), terminal, stderr)
			if warnings.Len() != 0 {
				fmt.Fprint(stderr, warnings.String())
			}

			return err
		},
	}
}

const chatTUIPageSize = 20

type chatTUIView uint8

const (
	chatTUIChannels chatTUIView = iota
	chatTUIHistory
	chatTUIThread
)

type chatTUIPosition struct {
	selected int
	detail   int
	next     string
}

type chatTUIItem interface {
	chatTUIID() string
}

func (c chatChannel) chatTUIID() string { return c.ID }
func (p chatPost) chatTUIID() string    { return p.ID }

type chatTUIList[T chatTUIItem] struct {
	chatTUIPosition
	items []T
	seen  map[string]struct{}
}

func (l *chatTUIList[T]) load(page chatPage[T], cursor string, prefix int) error {
	if page.Items == nil {
		return exit.New(exit.Failure, "Chat returned no items array")
	}

	if cursor != "" && page.NextCursor == cursor {
		return exit.New(exit.Failure, "Chat did not advance the page; press R to refresh")
	}

	if cursor == "" {
		l.items, l.selected = page.Items[:0], 0
		clear(l.seen)
	}

	for _, item := range page.Items {
		if l.remember(item.chatTUIID()) {
			l.items = append(l.items, item)
		}
	}

	l.next, l.detail = page.NextCursor, 0
	l.selected = min(l.selected, max(0, l.count(prefix)-1))

	return nil
}

func (l *chatTUIList[T]) remember(id string) bool {
	if id == "" {
		return true // Do not collapse distinct malformed rows into one.
	}

	if _, seen := l.seen[id]; seen {
		return false
	}

	if l.seen == nil {
		l.seen = make(map[string]struct{})
	}

	l.seen[id] = struct{}{}

	return true
}

func (l *chatTUIList[T]) acceptReceipt(item T, retry bool, prefix int) {
	id := item.chatTUIID()

	if pos := slices.IndexFunc(l.items, func(row T) bool { return row.chatTUIID() == id }); pos >= 0 {
		l.selected, l.detail = pos+prefix, 0

		return
	}

	// A replay can acknowledge a message older than the current page. Let
	// the server's history place it, rather than guessing where it belongs.
	if !retry {
		l.remember(id)
		l.items = slices.Insert(l.items, 0, item)
		l.selected, l.detail = prefix, 0
	}
}

func (l *chatTUIList[T]) count(prefix int) int {
	n := len(l.items) + prefix
	if l.next != "" {
		n++
	}

	return n
}

type chatTUIDestination struct{ channel, root string }

func (d chatTUIDestination) path() string {
	if d.root != "" {
		return chatThreadPath(d.channel, d.root)
	}

	return chatChannelPath(d.channel) + "/posts"
}

type chatTUIDraft struct {
	text      []rune
	caret     int
	requestID string // A send without a receipt must be retried unchanged.
	payload   []byte
}

type chatTUI struct {
	run  *chatRun
	done chan func()

	view      chatTUIView
	channels  chatTUIList[chatChannel]
	posts     chatTUIList[chatPost]
	replies   chatTUIList[chatThreadReply]
	root      chatPost
	rootID    string
	readLines int

	drafts      map[chatTUIDestination]*chatTUIDraft
	compose     bool
	busy        string
	notice      string
	cancelWork  context.CancelFunc
	discardRead bool
}

func (a *chatTUI) interact(parent context.Context, terminal *chatTerminal, stderr io.Writer) error {
	ctx, cancel := context.WithCancel(parent)
	a.refresh(ctx, "")
	err := terminal.interact(ctx, a)

	cancel()

	// Restore the terminal immediately, but let an in-flight Accounts refresh
	// finish saving a rotated credential before the process exits.
	err = errors.Join(err, terminal.close())

	if a.busy != "" {
		sending := a.compose

		a.finish(<-a.done)

		if sending {
			fmt.Fprintln(stderr, "Chat:", terminalText(a.notice))
		}
	}

	a.reportPending(stderr)

	if flushChatTerminalInput(int(terminal.fd)) != nil {
		return errors.Join(err, exit.New(exit.Failure, "could not discard pending Chat input"))
	}

	return err
}

func (a *chatTUI) reportPending(stderr io.Writer) {
	for destination, draft := range a.drafts {
		if draft.requestID == "" {
			continue
		}

		target := "post " + destination.channel
		if destination.root != "" {
			target = "thread reply " + destination.channel + " " + destination.root
		}

		fmt.Fprintf(stderr, "Chat send not confirmed. To retry with the same sign-in and exact text:\n"+
			"  hep chat %s --env %s --workspace %s --request-id %s --stdin\n",
			target, a.run.profile.Name, a.run.workspace, draft.requestID)
	}
}

// Only one request runs at a time. Its result is applied on the terminal loop,
// which also owns all navigation and draft state.
func (a *chatTUI) start(ctx context.Context, label string, work func(context.Context) func()) {
	ctx, a.cancelWork = context.WithCancel(ctx)

	a.busy, a.notice = label, ""

	go func() { a.done <- work(ctx) }()
}

func (a *chatTUI) finish(apply func()) {
	a.cancelWork()

	a.busy, a.cancelWork = "", nil
	if a.discardRead {
		a.discardRead = false
		return
	}

	apply()
}

func (a *chatTUI) position() (*chatTUIPosition, int) {
	switch a.view {
	case chatTUIHistory:
		return &a.posts.chatTUIPosition, a.posts.count(0)
	case chatTUIThread:
		prefix := 0
		if a.root.ID != "" {
			prefix = 1
		}

		return &a.replies.chatTUIPosition, a.replies.count(prefix)
	default:
		return &a.channels.chatTUIPosition, a.channels.count(0)
	}
}

func (a *chatTUI) channel() *chatChannel { return &a.channels.items[a.channels.selected] }

func (a *chatTUI) destination() chatTUIDestination {
	d := chatTUIDestination{channel: a.channel().ID}
	if a.view == chatTUIThread {
		d.root = a.rootID
	}

	return d
}

func (a *chatTUI) refresh(ctx context.Context, cursor string) {
	query := chatPageQuery(chatTUIPageSize, cursor)
	run := a.run

	switch a.view {
	case chatTUIChannels:
		loadChatTUIPage(ctx, a, &a.channels, "/channels?"+query, cursor, "Loading repository channels…")
	case chatTUIHistory:
		path := a.destination().path() + "?" + query
		loadChatTUIPage(ctx, a, &a.posts, path, cursor, "Loading channel history…")
	case chatTUIThread:
		d := a.destination()
		a.start(ctx, "Loading thread…", func(ctx context.Context) func() {
			page, err := run.readThread(ctx, d.channel, d.root, query)

			return func() {
				if err == nil {
					err = a.replies.load(page.chatPage, cursor, 1)
				}

				if err != nil {
					a.notice = err.Error()
				} else {
					a.root = page.Root
				}
			}
		})
	}
}

func loadChatTUIPage[T chatTUIItem](ctx context.Context, a *chatTUI, list *chatTUIList[T], path, cursor, label string) {
	run := a.run
	a.start(ctx, label, func(ctx context.Context) func() {
		page, err := chatFetchPage[T](ctx, run, path)

		return func() {
			if err == nil {
				err = list.load(page, cursor, 0)
			}

			if err != nil {
				a.notice = err.Error()
			}
		}
	})
}

func (a *chatTUI) key(ctx context.Context, key chatTUIKey) bool {
	if key.code == chatKeyQuit {
		return false
	}

	if a.busy != "" && (key.code != chatKeyEscape || a.compose) {
		return true
	}

	if key.code == chatKeyEscape {
		if a.busy != "" && !a.discardRead {
			a.cancelWork()
			a.discardRead, a.busy = true, "Cancelling read…"
		}

		switch {
		case a.compose:
			a.compose = false
		case a.view > chatTUIChannels:
			a.view--
		}

		a.notice = ""

		return true
	}

	if a.compose {
		a.editDraft(ctx, key)
		return true
	}

	if !key.paste {
		a.navigate(ctx, key)
	}

	return true
}

func (a *chatTUI) navigate(ctx context.Context, key chatTUIKey) {
	pos, count := a.position()
	selected := pos.selected

	switch key.code {
	case chatKeyUp:
		pos.selected = max(0, selected-1)
	case chatKeyDown:
		pos.selected = min(max(0, count-1), selected+1)
	case chatKeyPageUp:
		pos.detail = max(0, pos.detail-a.readLines)
	case chatKeyPageDown:
		pos.detail += a.readLines // Render clamps this to the last readable line.
	case chatKeyEnter:
		if pos.next != "" && selected == count-1 {
			a.refresh(ctx, pos.next)
		} else if count != 0 {
			a.open(ctx, selected)
		}
	case chatKeyText:
		switch key.text {
		case 'r', 'R':
			a.refresh(ctx, "")
		case 'c', 'C':
			if a.view != chatTUIChannels {
				a.beginDraft()
			}
		}
	}

	if pos.selected != selected {
		pos.detail, a.notice = 0, ""
	}
}

func (a *chatTUI) open(ctx context.Context, index int) {
	switch a.view {
	case chatTUIChannels:
		if !chatUUID.MatchString(a.channel().ID) {
			a.notice = "Chat returned an invalid channel ID"
			return
		}

		a.view, a.posts = chatTUIHistory, chatTUIList[chatPost]{}
	case chatTUIHistory:
		id := a.posts.items[index].ID
		if !chatUUID.MatchString(id) {
			a.notice = "Chat returned an invalid post ID"
			return
		}

		a.view, a.rootID, a.root = chatTUIThread, id, a.posts.items[index]
		a.replies = chatTUIList[chatThreadReply]{}
	case chatTUIThread:
		return // Selected replies are already readable below the list.
	}

	a.refresh(ctx, "")
}

func (a *chatTUI) beginDraft() {
	d := a.destination()
	if a.channel().Repository.Archived && !a.canReplayArchived(d) {
		a.notice = "Archived: read-only"
		return
	}

	if a.drafts[d] == nil {
		a.drafts[d] = &chatTUIDraft{}
	}

	a.compose, a.notice = true, ""
}

func (a *chatTUI) canReplayArchived(d chatTUIDestination) bool {
	draft := a.drafts[d]
	return d.root != "" && draft != nil && draft.requestID != ""
}

func (a *chatTUI) editDraft(ctx context.Context, key chatTUIKey) {
	d := a.destination()
	draft := a.drafts[d]

	if key.code == chatKeySend {
		a.send(ctx, d, draft)
		return
	}

	if draft.requestID != "" {
		return
	}

	switch key.code {
	case chatKeyLeft:
		draft.caret = max(0, draft.caret-1)
	case chatKeyRight:
		draft.caret = min(len(draft.text), draft.caret+1)
	case chatKeyBackspace:
		if draft.caret > 0 {
			draft.text = slices.Delete(draft.text, draft.caret-1, draft.caret)
			draft.caret--
		}
	case chatKeyEnter:
		a.insert(draft, '\n')
	case chatKeyText:
		a.insert(draft, key.text)
	}
}

func (a *chatTUI) insert(draft *chatTUIDraft, r rune) {
	if len(draft.text) >= chatMaxText {
		a.notice = "Messages can contain up to 10000 characters"
		return
	}

	draft.text = slices.Insert(draft.text, draft.caret, r)
	draft.caret++
	a.notice = ""
}

func (a *chatTUI) send(ctx context.Context, d chatTUIDestination, draft *chatTUIDraft) {
	retry := draft.requestID != ""
	if !retry {
		text := string(draft.text)
		if strings.TrimSpace(text) == "" {
			a.notice = "Write a message before sending"
			return
		}

		id := newChatRequestID()

		payload, err := chatTextPayload(text, id)
		if err != nil {
			a.notice = "Could not prepare the message"
			return
		}

		draft.requestID, draft.payload = id, payload
	}

	run, payload := a.run, draft.payload
	a.start(ctx, "Sending…", func(ctx context.Context) func() {
		post, err := run.sendChatText(ctx, d.path(), payload)
		if err == nil && !chatUUID.MatchString(post.ID) {
			err = exit.New(exit.Failure, "Chat returned no message receipt")
		}

		return func() { a.sent(d, draft, retry, post, err) }
	})
}

func (a *chatTUI) sent(d chatTUIDestination, draft *chatTUIDraft, retry bool, post chatPost, err error) {
	if err != nil {
		a.notice = err.Error()

		if code := exit.CodeOf(err); !retry && code != exit.Failure && code != exit.Interrupted {
			draft.requestID, draft.payload = "", nil
		}

		if errors.Is(err, errChatArchived) {
			a.channel().Repository.Archived = true
			a.compose = false
		}

		return
	}

	delete(a.drafts, d)
	a.compose = false

	if d.root == "" {
		a.posts.acceptReceipt(post, retry, 0)
		a.notice = "Posted to channel"
	} else {
		a.replies.acceptReceipt(chatThreadReply{chatPost: post}, retry, 1)
		a.notice = "Reply posted"
	}
}
