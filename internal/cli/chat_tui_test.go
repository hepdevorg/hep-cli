package cli

import (
	"slices"
	"testing"
)

func TestChatTUIUnseenReplayWaitsForItsHistoryPage(t *testing.T) {
	latest := chatPost{ID: "latest", Body: "New update"}
	middle := chatPost{ID: "middle", Body: "Earlier update"}
	committed := chatPost{ID: "committed", Body: "Recovered draft"}

	var view chatTUIList[chatPost]

	if err := view.load(chatPage[chatPost]{Items: []chatPost{latest}, NextCursor: "older"}, "", 0); err != nil {
		t.Fatal(err)
	}

	view.acceptReceipt(committed, true, 0)

	if !slices.Equal(view.items, []chatPost{latest}) {
		t.Fatalf("the replay put an older message in the newest page: %+v", view.items)
	}

	if err := view.load(chatPage[chatPost]{Items: []chatPost{middle, committed}}, "older", 0); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(view.items, []chatPost{latest, middle, committed}) {
		t.Errorf("history did not place the recovered message in server order: %+v", view.items)
	}
}
