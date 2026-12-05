package cli

import (
	"slices"
	"testing"
	"time"
)

func TestChatTUIInputNeverSendsFromPasteOrPartialEscape(t *testing.T) {
	var input chatTUIInput

	var got []chatTUIKey

	now := time.Unix(1, 0)
	emit := func(key chatTUIKey) bool {
		got = append(got, key)
		return true
	}

	feed := func(chunk string) {
		for i := range len(chunk) {
			input.feed(chunk[i], now, emit)
		}
	}

	feed("\x1b")

	now = now.Add(chatEscapeWait)
	input.flushEscape(now, emit) // Bare Escape already went Back; a late paste prefix must still be consumed.
	feed("[20")
	feed("0~c\x13\x03\r\né\x1b[20")
	feed("1~")
	feed("\x1b[12")
	feed("\x13A") // An unsupported CSI cannot emit a send, either.
	feed("\x13")  // The only intentional hardware send.
	feed("\x03")  // Only an unpasted Ctrl-C quits.

	want := []chatTUIKey{
		{code: chatKeyEscape},
		{code: chatKeyText, text: 'c', paste: true},
		{code: chatKeyText, text: '\n', paste: true},
		{code: chatKeyText, text: 'é', paste: true},
		{code: chatKeySend},
		{code: chatKeyQuit},
	}
	if !slices.Equal(got, want) {
		t.Errorf("terminal keys: got %+v, want %+v", got, want)
	}
}
