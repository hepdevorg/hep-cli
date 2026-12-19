package approvals

import (
	"errors"

	"github.com/hepdevorg/hep-cli/pkg/approvals/internal/jcs"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"
)

// OptionPreview pairs an option with local capture inputs that must not be
// included in the submitted manifest.
type OptionPreview struct {
	manifest.Option

	After       string `json:"after"`
	MockupAfter string `json:"mockup_after,omitempty"`
}

// ParseOptionPreviews decodes one ordered list, rejecting duplicate keys,
// ignored fields and invalid Unicode without echoing local paths or URLs.
func ParseOptionPreviews(raw []byte) ([]OptionPreview, error) {
	var previews []OptionPreview
	if err := jcs.Unmarshal(raw, &previews); err != nil || len(previews) == 0 {
		return nil, errors.New(
			"expected a JSON array of options with id, label, after and optional description and mockup_after",
		)
	}

	return previews, nil
}
