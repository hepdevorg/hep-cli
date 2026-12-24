package cli

import (
	"regexp"
	"strings"
)

// asksToChoose finds prose that offers a reviewer several designs. Each
// pattern names designs by letter or asks for a preference; tried on the 307
// revisions of one workspace, they found the five that did so and no other.
var asksToChoose = regexp.MustCompile(strings.Join([]string{
	`\b[Rr]ecommend(?:ed|ing)?:? (?:[Oo]ption |[Dd]esign |[Ll]ayout )?[A-F]\b`,
	`\b[Ii]f you (?:would )?prefer\b`,
	`\b[Rr]equest(?:ing)? changes (?:and|to) (?:name|pick|choose|select|ask for)\b`,
	`\b[Aa]pprov(?:e|al|ing) (?:selects|picks|chooses|to choose|for|means) (?:[Oo]ption )?[A-F]\b`,
	`\b[A-F],? or (?:[Oo]ption )?[A-F]\b`,
	`\b[Ww]hich (?:one |option |design |layout |version )?(?:do |would )?you (?:prefer|like|want)\b`,
}, "|"))

// choiceWarning is what capture says when text offers designs that an
// approval cannot record, "" when it does not.
func choiceWarning(text string) string {
	found := asksToChoose.FindString(strings.Join(strings.Fields(text), " "))
	if found == "" {
		return ""
	}

	return `the summary or rationale seems to ask the reviewer to choose between designs ("` + found +
		`"). An approval records only the design captured here. Give each design its own --option A --label … ` +
		`--after …, --option B …, or describe only this one`
}
