package manifest_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"
)

// TestGitObjectFormats: a manifest names full Git object IDs, all SHA-1 or
// all SHA-256, as Approvals' own check does.
func TestGitObjectFormats(t *testing.T) {
	t.Parallel()

	short, long := strings.Repeat("a", 40), strings.Repeat("b", 64)

	for name, tc := range map[string]struct {
		commit, base, tree string
		// want is the one problem reported, "" for a valid manifest.
		want string
	}{
		"SHA-1":                {commit: short, base: short, tree: short},
		"SHA-256":              {commit: long, base: long, tree: long},
		"SHA-256 without base": {commit: long, tree: long},
		"39 digits":            {commit: short[1:], tree: short, want: "source.commit must be 40 or 64 lowercase hex"},
		"41 digits":            {commit: short, tree: short + "a", want: "source.covered[0].tree must be 40 or 64 lowercase hex"},
		"63 digits":            {commit: long, base: long[1:], tree: long, want: "source.base must be 40 or 64 lowercase hex"},
		"65 digits":            {commit: long + "b", tree: long, want: "source.commit must be 40 or 64 lowercase hex"},
		"uppercase SHA-1": {
			commit: strings.ToUpper(short), tree: short, want: "source.commit must be 40 or 64 lowercase hex",
		},
		"uppercase SHA-256": {
			commit: long, tree: strings.ToUpper(long), want: "source.covered[0].tree must be 40 or 64 lowercase hex",
		},
		"SHA-1 base of a SHA-256 commit": {
			commit: long, base: short, tree: long, want: "source.base must have the same length as source.commit",
		},
		"SHA-256 tree of a SHA-1 commit": {
			commit: short, base: short, tree: long,
			want: "source.covered[0].tree must have the same length as source.commit",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			artifact := manifest.ArtifactPrefix + strings.Repeat("1", 64)
			m := manifest.Manifest{
				Schema: manifest.Schema, WorkspaceID: "0b6f4c1e-8d5a-4f62-9c3e-2a7d9e1b5c40",
				ProposalID: "product-switcher", Type: manifest.TypeVisual, Title: "Product switcher",
				Source: manifest.Source{
					Repository: "github.com/acme/site", Commit: tc.commit, Base: tc.base,
					Covered: []manifest.Covered{{Path: "web", Tree: tc.tree}},
				},
				Captures: []manifest.Capture{{
					Side: manifest.SideAfter, Viewport: "desktop", Theme: "light", Width: 1440, Height: 1000,
					Artifact: artifact,
				}},
				CaptureEnv: manifest.CaptureEnv{Tool: "hep"},
			}

			err := m.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate = %v; want a valid manifest", err)
				}

				return
			}

			if !errors.Is(err, manifest.ErrInvalid) || err.Error() != manifest.ErrInvalid.Error()+": "+tc.want {
				t.Fatalf("Validate = %v; want only %q", err, tc.want)
			}
		})
	}
}
