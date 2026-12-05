package cli

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	chatTerminalEnter       = "\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[?2004h"
	chatTerminalLeave       = "\x1b[0m\x1b[?2004l\x1b[?7h\x1b[?25h\x1b[?1049l"
	chatTerminalMinW        = 48
	chatTerminalMinH        = 12
	chatEscapeWait          = 80 * time.Millisecond
	chatTerminalControlWait = 250 * time.Millisecond
)

type chatTerminal struct {
	fd, outFD int32
	outFlags  int
	state     *term.State
}

func openChatTerminal(terminalType string, in io.Reader, out io.Writer) (*chatTerminal, error) {
	stdin, inOK := in.(*os.File)

	stdout, outOK := out.(*os.File)
	if terminalType == "" || terminalType == "dumb" || !inOK || !outOK {
		return nil, exit.New(exit.Blocked, "hep chat tui needs an interactive ANSI terminal on stdin and stdout")
	}

	fd, outFD := stdin.Fd(), stdout.Fd()
	if fd > math.MaxInt32 || outFD > math.MaxInt32 ||
		!term.IsTerminal(int(fd)) || !term.IsTerminal(int(outFD)) {
		return nil, exit.New(exit.Blocked, "hep chat tui needs an interactive ANSI terminal on stdin and stdout")
	}

	flags, err := unix.FcntlInt(outFD, unix.F_GETFL, 0)
	if err != nil {
		return nil, exit.New(exit.Blocked, "could not inspect the Chat terminal")
	}

	if flags&unix.O_NONBLOCK == 0 {
		if err = unix.SetNonblock(int(outFD), true); err != nil {
			return nil, exit.New(exit.Blocked, "could not enable nonblocking Chat terminal output")
		}
	}

	t := &chatTerminal{fd: int32(fd), outFD: int32(outFD), outFlags: flags}

	state, err := term.MakeRaw(int(fd))
	if err != nil {
		return nil, errors.Join(
			exit.New(exit.Blocked, "could not put the terminal in interactive mode"),
			t.restoreFlags(),
		)
	}

	t.state = state
	if err = t.writeControl(chatTerminalEnter); err != nil {
		return nil, errors.Join(exit.New(exit.Failure, "could not open the Chat screen"), t.close())
	}

	return t, nil
}

func (t *chatTerminal) close() error {
	// A stalled terminal must not prevent cooked-mode restoration. Discard
	// input after Restore (which does not flush it), before returning control
	// to the shell; none of the unread TUI keystrokes belongs to the shell.
	restoreErr := term.Restore(int(t.fd), t.state)
	flushErr := flushChatTerminalInput(int(t.fd))
	writeErr := t.writeControl(chatTerminalLeave)
	flagsErr := t.restoreFlags()

	switch {
	case restoreErr != nil || flushErr != nil || flagsErr != nil:
		return exit.New(exit.Failure, "could not restore the Chat terminal")
	case writeErr != nil:
		return exit.New(exit.Failure, "could not close the Chat screen")
	default:
		return nil
	}
}

func (t *chatTerminal) restoreFlags() error {
	if t.outFlags&unix.O_NONBLOCK != 0 {
		return nil
	}

	if err := unix.SetNonblock(int(t.outFD), false); err != nil {
		return exit.New(exit.Failure, "could not restore terminal output flags")
	}

	return nil
}

func (t *chatTerminal) writeControl(seq string) error {
	deadline := time.Now().Add(chatTerminalControlWait)

	data := []byte(seq)
	for len(data) > 0 {
		n, err := unix.Write(int(t.outFD), data)
		if errors.Is(err, unix.EAGAIN) {
			if err = t.waitWritable(deadline); err != nil {
				return err
			}

			continue
		}

		if errors.Is(err, unix.EINTR) {
			if !time.Now().Before(deadline) {
				return err
			}

			continue
		}

		if err != nil {
			return err
		}

		if n == 0 {
			return io.ErrShortWrite
		}

		data = data[n:]
	}

	return nil
}

func (t *chatTerminal) waitWritable(deadline time.Time) error {
	poll := []unix.PollFd{{Fd: t.outFD, Events: unix.POLLOUT}}

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return unix.EAGAIN
		}

		n, err := unix.Poll(poll, int((remaining+time.Millisecond-1)/time.Millisecond))
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return err
		case n == 0:
			return unix.EAGAIN
		case poll[0].Revents&unix.POLLOUT == 0:
			return io.ErrClosedPipe
		default:
			return nil
		}
	}
}

// Terminal diagnostics are best-effort. A terminal that cannot accept an
// exit sequence must not hold the process here while it reports that error.
// Redirected stderr keeps its usual behavior.
func chatTUIDiagnosticWriter(w io.Writer) io.Writer {
	file, ok := w.(*os.File)
	if !ok {
		return w
	}

	conn, err := file.SyscallConn()
	if err != nil {
		return w
	}

	isTTY := false
	if conn.Control(func(fd uintptr) { isTTY = term.IsTerminal(int(fd)) }) == nil && isTTY {
		return chatTUITerminalDiagnostic{conn}
	}

	return w
}

type chatTUITerminalDiagnostic struct{ conn syscall.RawConn }

func (d chatTUITerminalDiagnostic) Write(data []byte) (int, error) {
	var (
		n   int
		err error
	)

	controlErr := d.conn.Control(func(fd uintptr) {
		n, err = writeChatTUITerminalDiagnostic(fd, data)
	})
	if controlErr != nil {
		return 0, controlErr
	}

	return n, err
}

func writeChatTUITerminalDiagnostic(fd uintptr, data []byte) (int, error) {
	flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
	if err != nil {
		return 0, err
	}

	blocking := flags&unix.O_NONBLOCK == 0
	if blocking {
		if err = unix.SetNonblock(int(fd), true); err != nil {
			return 0, err
		}
	}

	n, err := unix.Write(int(fd), data)
	if blocking {
		if restoreErr := unix.SetNonblock(int(fd), false); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}
	}

	if err == nil && n < len(data) {
		err = io.ErrShortWrite
	}

	return max(0, n), err
}

func (t *chatTerminal) interact(ctx context.Context, app *chatTUI) error {
	var (
		input         chatTUIInput
		buf           [4096]byte
		width, height int
		pending       []byte
	)

	poll := [...]unix.PollFd{{Fd: t.fd, Events: unix.POLLIN}, {Fd: t.outFD}}
	dirty := true
	key := func(k chatTUIKey) bool {
		dirty = true

		if width < chatTerminalMinW || height < chatTerminalMinH {
			return k.code != chatKeyQuit
		}

		return app.key(ctx, k)
	}

	for ctx.Err() == nil {
		select {
		case apply := <-app.done:
			app.finish(apply)

			dirty = true
		default:
		}

		w, h, err := term.GetSize(int(t.outFD))
		if err != nil {
			return exit.New(exit.Failure, "could not measure the Chat terminal")
		}

		dirty = dirty || w != width || h != height
		width, height = w, h

		if dirty && len(pending) == 0 {
			pending = []byte(app.frame(w, h))
			dirty = false
		}

		poll[1].Events = 0
		if len(pending) > 0 {
			poll[1].Events = unix.POLLOUT
		}

		n, err := unix.Poll(poll[:], 40) // Notice responses, resizes, cancellation and bare Escape.
		if err != nil && !errors.Is(err, unix.EINTR) {
			return exit.New(exit.Failure, "could not read the Chat terminal")
		}

		now := time.Now()
		if !input.flushEscape(now, key) {
			return nil
		}

		if n <= 0 || err != nil {
			continue
		}

		if poll[0].Revents != 0 {
			if keepGoing, readErr := t.readKeys(buf[:], &input, now, key); readErr != nil || !keepGoing {
				return readErr
			}
		}

		if len(pending) > 0 && poll[1].Revents != 0 {
			written, writeErr := unix.Write(int(t.outFD), pending)
			if writeErr != nil && !errors.Is(writeErr, unix.EINTR) && !errors.Is(writeErr, unix.EAGAIN) {
				return exit.New(exit.Failure, "could not write the Chat screen")
			}

			if written > 0 {
				pending = pending[written:]
			}
		}
	}

	return ctx.Err()
}

func (t *chatTerminal) readKeys(
	buf []byte,
	input *chatTUIInput,
	now time.Time,
	key func(chatTUIKey) bool,
) (bool, error) {
	count, err := unix.Read(int(t.fd), buf)
	switch {
	case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
		return true, nil
	case errors.Is(err, unix.EIO), err == nil && count == 0:
		return false, nil
	case err != nil:
		return false, exit.New(exit.Failure, "could not read the Chat terminal")
	}

	for _, b := range buf[:count] {
		if !input.feed(b, now, key) {
			return false, nil
		}
	}

	return true, nil
}

type chatTUIKeyCode uint8

const (
	chatKeyText chatTUIKeyCode = iota
	chatKeyEnter
	chatKeyQuit
	chatKeyEscape
	chatKeySend
	chatKeyUp
	chatKeyDown
	chatKeyLeft
	chatKeyRight
	chatKeyPageUp
	chatKeyPageDown
	chatKeyBackspace
)

type chatTUIKey struct {
	code  chatTUIKeyCode
	text  rune
	paste bool
}

type chatTUIInput struct {
	escapeAt time.Time
	mode     byte // ESC, '[' (CSI), 'O' (SS3), or zero for plain input.
	seq      [12]byte
	seqLen   int
	paste    bool
	pasteEnd int
	pasteCR  bool
	utf      [utf8.UTFMax]byte
	utfLen   int
}

func (p *chatTUIInput) flushEscape(now time.Time, emit func(chatTUIKey) bool) bool {
	if p.mode == 0x1b && !p.escapeAt.IsZero() && now.Sub(p.escapeAt) >= chatEscapeWait {
		// Keep looking for a delayed CSI/SS3 prefix, including a paste start.
		p.escapeAt = time.Time{}
		return emit(chatTUIKey{code: chatKeyEscape})
	}

	return true
}

func (p *chatTUIInput) feed(b byte, now time.Time, emit func(chatTUIKey) bool) bool {
	if p.paste {
		return p.feedPaste(b, emit)
	}

	if b == 0x03 {
		return emit(chatTUIKey{code: chatKeyQuit})
	}

	if b == 0x1b {
		p.mode, p.escapeAt, p.utfLen = b, now, 0
		return true
	}

	switch p.mode {
	case 0x1b:
		if b == '[' || b == 'O' {
			p.mode, p.seqLen = b, 0
			return true
		}

		p.mode = 0
		if !p.escapeAt.IsZero() {
			return true // An Alt key, not a standalone Escape.
		}
	case '[', 'O':
		return p.escapeSequence(b, emit)
	}

	switch b {
	case '\r', '\n':
		p.utfLen = 0
		return emit(chatTUIKey{code: chatKeyEnter})
	case '\b', 0x7f:
		p.utfLen = 0
		return emit(chatTUIKey{code: chatKeyBackspace})
	case 0x13:
		p.utfLen = 0
		return emit(chatTUIKey{code: chatKeySend})
	default:
		return p.text(b, emit)
	}
}

func (p *chatTUIInput) escapeSequence(b byte, emit func(chatTUIKey) bool) bool {
	if b < 0x40 || b > 0x7e {
		if p.seqLen < len(p.seq) {
			p.seq[p.seqLen] = b
			p.seqLen++
		}

		return true
	}

	mode := p.mode
	p.mode = 0

	if p.seqLen == 0 {
		switch b {
		case 'A':
			return emit(chatTUIKey{code: chatKeyUp})
		case 'B':
			return emit(chatTUIKey{code: chatKeyDown})
		case 'C':
			return emit(chatTUIKey{code: chatKeyRight})
		case 'D':
			return emit(chatTUIKey{code: chatKeyLeft})
		}
	}

	if mode == '[' && b == '~' {
		switch string(p.seq[:p.seqLen]) {
		case "5":
			return emit(chatTUIKey{code: chatKeyPageUp})
		case "6":
			return emit(chatTUIKey{code: chatKeyPageDown})
		case "200":
			p.paste, p.pasteEnd, p.pasteCR = true, 0, false
		}
	}

	return true
}

func (p *chatTUIInput) feedPaste(b byte, emit func(chatTUIKey) bool) bool {
	const end = "\x1b[201~"
	if b == end[p.pasteEnd] {
		p.pasteEnd++
		if p.pasteEnd == len(end) {
			p.paste, p.utfLen = false, 0
		}

		return true
	}

	if p.pasteEnd != 0 {
		// A non-delimiter ESC is not inserted; its printable suffix remains text.
		for i := 1; i < p.pasteEnd; i++ {
			if !p.text(end[i], emit) {
				return false
			}
		}

		p.pasteEnd = 0
		if b == 0x1b {
			p.pasteEnd = 1
			return true
		}
	}

	crlf := p.pasteCR && b == '\n'
	p.pasteCR = b == '\r'

	switch {
	case crlf:
		return true
	case b == '\r' || b == '\n':
		p.utfLen = 0
		return emit(chatTUIKey{code: chatKeyText, text: '\n', paste: true})
	case b == '\t':
		p.utfLen = 0
		return emit(chatTUIKey{code: chatKeyText, text: '\t', paste: true})
	default:
		return p.text(b, emit)
	}
}

func (p *chatTUIInput) text(b byte, emit func(chatTUIKey) bool) bool {
	if b&0xc0 != 0x80 {
		p.utfLen = 0 // A new character also drops any preceding invalid UTF-8.
	}

	p.utf[p.utfLen] = b
	p.utfLen++

	if !utf8.FullRune(p.utf[:p.utfLen]) {
		return true
	}

	r, n := utf8.DecodeRune(p.utf[:p.utfLen])
	p.utfLen = 0

	return unicode.IsControl(r) || (r == utf8.RuneError && n == 1) ||
		emit(chatTUIKey{code: chatKeyText, text: r, paste: p.paste})
}
