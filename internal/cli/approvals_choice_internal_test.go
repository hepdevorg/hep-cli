package cli

import "testing"

// Catches a choice offered in prose, which an approval cannot record, going
// unnoticed, and the warning firing on ordinary summaries until agents
// ignore it.
func TestChoiceWarning(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]bool{
		// Sentences that agents submitted.
		"I recommend A, Queue tabs. Pending keeps all open decisions visible.":                true,
		"If you prefer either alternative, request changes and name it.":                      true,
		"Approve for A, or request changes and name B, C or the combination you prefer.":      true,
		"Approve to choose A, or request changes naming B or C.":                              true,
		"Approval selects A; for B or C, request changes and name the layout.":                true,
		"Two layouts are in the mockup. Which one do\nyou prefer?":                            true,
		"The mark is shown at the vendor's own light or dark variant for the theme.":          false,
		"If you accept everything except one of them, say which in your decision note.":       false,
		"Approve, Approve as local variant (for promotions), Reject and Withdraw.":            false,
		"With named options, you pick one in the bar (nothing is preselected).":               false,
		"Request changes opens a comment box. We recommend a shorter label for the button.":   false,
		"People with an A or AAAA record see the same page; approve for the whole workspace.": false,
		"Approving takes one click. A reviewer can compare both captures before they decide.": false,
	} {
		if got := choiceWarning(text); (got != "") != want {
			t.Errorf("%q: warning %q, want one: %t", text, got, want)
		}
	}
}
