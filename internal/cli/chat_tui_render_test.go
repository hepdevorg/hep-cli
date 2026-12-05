package cli

import (
	"slices"
	"testing"
)

func TestChatTUIWrapsWholeGraphemesByCellWidth(t *testing.T) {
	t.Parallel()

	const heart = "❤️"
	if got := chatTUIWrap("ab"+heart+"\ne\u0301", 3); !slices.Equal(got, []string{"ab", heart, "e\u0301"}) {
		t.Fatalf("wrapped lines split or miscounted a grapheme: %q", got)
	}

	if got := chatTUICrop("ab"+heart, 3); got != "ab" {
		t.Fatalf("cropped line crosses the terminal edge: %q", got)
	}
}
