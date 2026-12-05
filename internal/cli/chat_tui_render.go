package cli

import (
	"strings"

	"github.com/rivo/uniseg"
)

func (a *chatTUI) frame(columns, rows int) string {
	const clearScreen = "\x1b[H\x1b[J"

	if columns < chatTerminalMinW || rows < chatTerminalMinH {
		return clearScreen + chatTUICrop("Resize terminal to 48×12. Ctrl-C quits.", columns)
	}

	var screen strings.Builder
	screen.WriteString(clearScreen)

	line := func(text string) {
		screen.WriteString(chatTUICrop(text, columns))
		screen.WriteString("\r\n")
	}

	line("hep Chat [" + a.run.profile.Name + "]  /  " + a.title())
	line("Workspace " + a.run.workspace)
	line("")

	status := a.notice
	if a.busy != "" {
		status = a.busy
	}

	statusLines := chatTUIWrap(terminalText(status), columns)
	// Leave room for the content and key legend even if an error is very long.
	statusLines = statusLines[:min(3, len(statusLines))]
	space := rows - 6 - len(statusLines)

	var primary, secondary string

	if a.compose {
		a.drawDraft(line, columns, space)
		primary, secondary = a.draftKeys()
	} else {
		a.drawPage(line, columns, space)
		primary, secondary = a.browseKeys()
	}

	line("")

	for _, text := range statusLines {
		line(text)
	}

	line(primary)
	screen.WriteString(chatTUICrop(secondary, columns))

	return screen.String()
}

func (a *chatTUI) title() string {
	if a.view == chatTUIChannels {
		return "Repository channels"
	}

	channel := a.channel()

	name := terminalText(channel.Repository.FullName)
	if a.view == chatTUIThread {
		return "Thread / " + name
	}

	return "Channel / " + name
}

func (a *chatTUI) browseKeys() (string, string) {
	if a.view == chatTUIChannels {
		return "Up/Down Select   Enter Open / Load more", "R Refresh   Ctrl-C Quit"
	}

	keys := "R Refresh   Esc Back   Ctrl-C Quit"
	if !a.channel().Repository.Archived {
		keys = "C Compose   " + keys
	} else if a.canReplayArchived(a.destination()) {
		keys = "C Resume   " + keys
	}

	if a.view == chatTUIThread {
		return "Up/Down Select   PgUp/PgDn Read   Enter More", keys
	}

	return "Up/Down Select   PgUp/PgDn Read   Enter Open", keys
}

func (a *chatTUI) draftKeys() (string, string) {
	if draft := a.drafts[a.destination()]; draft.requestID != "" {
		return "Ctrl-S retries the same message", "Esc Back (keep draft)   Ctrl-C Quit"
	}

	return "Enter New line   Ctrl-S Send", "Left/Right Edit   Esc Back   Ctrl-C Quit"
}

func (a *chatTUI) drawPage(line func(string), columns, space int) {
	pos, count := a.position()
	if a.view != chatTUIChannels && a.channel().Repository.Archived {
		line("Archived: read-only")

		space--
	}

	if count == 0 {
		line(a.emptyMessage())
		blankChatTUILines(line, space-1)

		return
	}

	limit := space
	if a.view != chatTUIChannels {
		limit = max(1, space/3)
	}

	shown := min(count, limit)
	start := max(0, pos.selected-shown+1)

	for i := start; i < start+shown; i++ {
		mark := "  "
		if i == pos.selected {
			mark = "> "
		}

		var label string

		if pos.next != "" && i == count-1 {
			if a.view == chatTUIChannels {
				label = "Load more repositories…"
			} else {
				label = "Load older messages…"
			}
		} else {
			label = a.row(i, columns-2)
		}

		line(mark + label)
	}

	space -= shown
	if a.view != chatTUIChannels && space > 1 && (pos.next == "" || pos.selected != count-1) {
		line("")
		a.drawDetail(line, pos, columns, space-1)
	} else {
		blankChatTUILines(line, space)
	}
}

func (a *chatTUI) emptyMessage() string {
	switch {
	case a.view == chatTUIChannels && a.channels.items != nil:
		return "No readable repository channels."
	case a.view == chatTUIHistory && a.posts.items != nil:
		return "No channel posts yet."
	default:
		return ""
	}
}

func (a *chatTUI) row(index, columns int) string {
	if a.view == chatTUIChannels {
		channel := a.channels.items[index]

		name := terminalText(channel.Repository.FullName)
		if channel.Repository.Archived {
			name = chatTUICrop(name, columns-len(" [archived]")) + " [archived]"
		}

		return name
	}

	post, device := a.message(index)
	speaker := chatTUISpeaker(post, device)
	preview, _, _ := strings.Cut(post.Body, "\n")

	if a.view == chatTUIThread && index == 0 {
		speaker = "Root / " + speaker
	}

	return speaker + ": " + terminalText(chatTUICrop(preview, columns))
}

func (a *chatTUI) message(index int) (chatPost, string) {
	switch {
	case a.view == chatTUIHistory:
		return a.posts.items[index], ""
	case index == 0 && a.root.ID != "":
		return a.root, ""
	default:
		reply := a.replies.items[index-1]
		return reply.chatPost, reply.DeviceName
	}
}

func chatTUISpeaker(post chatPost, device string) string {
	actor := terminalText(post.AuthorLogin)
	if actor == "" {
		actor = "Unknown author"
	}

	if device != "" {
		return terminalText(device) + " (local agent; shared by " + actor + ")"
	}

	return actor
}

func (a *chatTUI) drawDetail(line func(string), pos *chatTUIPosition, columns, space int) {
	post, device := a.message(pos.selected)

	caption := chatTUISpeaker(post, device)
	if post.CreatedAt != "" {
		caption += "  /  " + terminalText(post.CreatedAt)
	}

	if space > 1 {
		line(caption)

		space--
	}

	body := chatTUIWrap(chatTUISafeBody(post.Body), columns)

	label := len(body) > space && space > 1
	if label {
		space-- // A dedicated line for the viewport position.
	}

	a.readLines = max(1, space-1)
	pos.detail = min(pos.detail, max(0, len(body)-space))
	shown := min(len(body)-pos.detail, space)

	for _, text := range body[pos.detail : pos.detail+shown] {
		line(text)
	}

	if label {
		line("PgUp/PgDn to read more")
	}

	blankChatTUILines(line, space-shown)
}

func (a *chatTUI) drawDraft(line func(string), columns, space int) {
	d := a.destination()
	draft := a.drafts[d]

	if d.root == "" {
		line("Draft channel post")
	} else {
		line("Draft reply")
	}

	space--
	head := chatTUISafeBody(string(draft.text[:draft.caret]))
	tail := chatTUISafeBody(string(draft.text[draft.caret:]))

	if draft.requestID == "" {
		head += "▏"
	}

	body := chatTUIWrap(head+tail, columns)
	caretRow := len(chatTUIWrap(head, columns)) - 1
	start := max(0, caretRow-space+1)
	shown := min(space, len(body)-start)

	for _, text := range body[start : start+shown] {
		line(text)
	}

	blankChatTUILines(line, space-shown)
}

func blankChatTUILines(line func(string), count int) {
	for range count {
		line("")
	}
}

func chatTUISafeBody(body string) string {
	var out strings.Builder

	first := true
	for line := range strings.SplitSeq(body, "\n") {
		if !first {
			out.WriteByte('\n')
		}

		out.WriteString(terminalText(line))

		first = false
	}

	return out.String()
}

func chatTUIWrap(text string, columns int) []string {
	var lines []string

	start, used, state := 0, 0, -1

	for rest := text; len(rest) > 0; {
		offset := len(text) - len(rest)
		cluster, next, cells, nextState := uniseg.FirstGraphemeClusterInString(rest, state)
		rest, state = next, nextState

		switch cluster {
		case "\n":
			lines = append(lines, text[start:offset])
			start, used = offset+len(cluster), 0
		default:
			if used+cells > columns && start != offset {
				lines = append(lines, text[start:offset])
				start, used = offset, 0
			}

			used += cells
		}
	}

	return append(lines, text[start:])
}

func chatTUICrop(text string, columns int) string {
	used, state := 0, -1

	for rest := text; len(rest) > 0; {
		_, next, cells, nextState := uniseg.FirstGraphemeClusterInString(rest, state)

		used += cells
		if used > columns {
			return text[:len(text)-len(rest)]
		}

		rest, state = next, nextState
	}

	return text
}
