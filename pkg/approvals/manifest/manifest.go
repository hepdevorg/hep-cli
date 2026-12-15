// Package manifest defines hepa.manifest/v1 documents and their revision hashes.
package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hepdevorg/hep-cli/pkg/approvals/internal/jcs"
)

const (
	// Schema is the value of the manifest's "schema" member.
	Schema = "hepa.manifest/v1"
	// TypeVisual is the visual proposal type (before/after captures and
	// mockups).
	TypeVisual = "visual"
	// ArtifactPrefix prefixes every artifact reference: "sha256:<64 hex>".
	ArtifactPrefix = "sha256:"

	// SideBefore and SideAfter are the two sides of a visual change.
	SideBefore = "before"
	SideAfter  = "after"

	// BundleManifest is the manifest's file name in a local bundle.
	BundleManifest = "manifest.json"
	// MaxSize is the largest supported manifest in bytes.
	MaxSize = 1 << 20
)

// ErrInvalid is returned for a manifest that is not a valid
// hepa.manifest/v1 document.
var ErrInvalid = errors.New("manifest: invalid hepa.manifest/v1 document")

var submissionHarness = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)

type (
	// Manifest is a hepa.manifest/v1 document.
	Manifest struct {
		Schema      string     `json:"schema"`
		WorkspaceID string     `json:"workspace_id"`
		ProposalID  string     `json:"proposal_id"`
		Type        string     `json:"type"`
		Title       string     `json:"title"`
		Summary     string     `json:"summary,omitempty"`
		Harness     string     `json:"harness,omitempty"`
		Rationale   string     `json:"rationale,omitempty"`
		PolicyID    string     `json:"policy_id,omitempty"`
		Source      Source     `json:"source"`
		Diff        *Diff      `json:"diff,omitempty"`
		Captures    []Capture  `json:"captures"`
		Mockups     []Mockup   `json:"mockups,omitempty"`
		CaptureEnv  CaptureEnv `json:"capture_env"`
	}

	// Source is the repository state the evidence was captured from.
	Source struct {
		Repository string    `json:"repository"`
		Commit     string    `json:"commit"`
		Base       string    `json:"base,omitempty"`
		Covered    []Covered `json:"covered"`
	}

	// Covered is one covered path and its git tree hash at the commit.
	Covered struct {
		Path string `json:"path"`
		Tree string `json:"tree"`
	}

	// Diff summarizes the code change; its artifact is the diff itself.
	Diff struct {
		Artifact   string `json:"artifact"`
		Files      int    `json:"files"`
		Insertions int    `json:"insertions"`
		Deletions  int    `json:"deletions"`
	}

	// Capture is one screenshot of one side at one viewport and theme.
	Capture struct {
		Side     string `json:"side"`
		Viewport string `json:"viewport"`
		Theme    string `json:"theme"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		Label    string `json:"label,omitempty"`
		Artifact string `json:"artifact"`
	}

	// Mockup is one interactive static bundle of one side.
	Mockup struct {
		Side  string       `json:"side"`
		Name  string       `json:"name"`
		Entry string       `json:"entry"`
		Files []MockupFile `json:"files"`
	}

	// MockupFile is one file of a mockup, by its path inside the mockup.
	MockupFile struct {
		Path     string `json:"path"`
		Artifact string `json:"artifact"`
	}

	// CaptureEnv describes how the captures were rendered.
	CaptureEnv struct {
		Tool          string  `json:"tool"`
		Browser       string  `json:"browser,omitempty"`
		DeviceScale   float64 `json:"device_scale,omitempty"`
		ReducedMotion bool    `json:"reduced_motion,omitempty"`
	}
)

// Parse validates a manifest and rejects any fields that do not round-trip
// exactly, including duplicate, unknown, miscapitalized and empty optional fields.
func Parse(raw []byte) (*Manifest, error) {
	if len(raw) > MaxSize {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrInvalid, MaxSize)
	}

	var m Manifest
	if err := jcs.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	if err := m.Validate(); err != nil {
		return nil, err
	}

	return &m, nil
}

// Canonical returns the RFC 8785 canonical form of a manifest document and
// its revision hash, SHA-256 over those bytes in lowercase hex. The hash is
// over the document as submitted, not over a re-encoding of Manifest.
func Canonical(raw []byte) (canonical []byte, revision string, err error) {
	canonical, err = jcs.Canonicalize(raw)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	sum := sha256.Sum256(canonical)

	return canonical, hex.EncodeToString(sum[:]), nil
}

// Artifacts returns the hex SHA-256 of every artifact the manifest
// references (diff, captures, mockup files), sorted and without duplicates.
func (m *Manifest) Artifacts() []string {
	refs := make([]string, 0, 1+len(m.Captures))
	if m.Diff != nil {
		refs = append(refs, m.Diff.Artifact)
	}

	for _, c := range m.Captures {
		refs = append(refs, c.Artifact)
	}

	for _, mockup := range m.Mockups {
		for _, f := range mockup.Files {
			refs = append(refs, f.Artifact)
		}
	}

	for i, ref := range refs {
		refs[i] = strings.TrimPrefix(ref, ArtifactPrefix)
	}

	slices.Sort(refs)

	return slices.Compact(refs)
}

// BundleArtifactPath returns the bundle-relative path of an artifact by hash.
func BundleArtifactPath(sha256Hex string) string { return "artifacts/sha256/" + sha256Hex }

// Validate checks the structure every hepa.manifest/v1 document must have.
// The API applies additional type-specific submission rules.
func (m *Manifest) Validate() error {
	var problems []string

	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if m.Schema != Schema {
		fail("schema must be %q", Schema)
	}

	if !IsUUID(m.WorkspaceID) {
		fail("workspace_id must be a lowercase UUID")
	}

	if !IsProposalID(m.ProposalID) {
		fail("proposal_id must match [a-z0-9][a-z0-9-]{0,79}")
	}

	if m.Type != TypeVisual {
		fail("type must be %q", TypeVisual)
	}

	if strings.TrimSpace(m.Title) == "" {
		fail("title is required")
	}

	m.validateSource(fail)

	if m.Diff != nil {
		if !IsArtifact(m.Diff.Artifact) {
			fail("diff.artifact must be sha256:<64 lowercase hex>")
		}

		if m.Diff.Files < 0 || m.Diff.Insertions < 0 || m.Diff.Deletions < 0 {
			fail("diff counts must not be negative")
		}
	}

	m.validateCaptures(fail)
	m.validateMockups(fail)

	if strings.TrimSpace(m.CaptureEnv.Tool) == "" {
		fail("capture_env.tool is required")
	}

	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalid, strings.Join(problems, "; "))
	}

	return nil
}

// ValidateSubmission checks new-revision metadata. Historical manifests can
// still be parsed and verified without metadata that was not required then.
func (m *Manifest) ValidateSubmission() error {
	if strings.TrimSpace(m.Summary) == "" || len(m.Summary) > 8000 ||
		!utf8.ValidString(m.Summary) || strings.ContainsRune(m.Summary, 0) {
		return fmt.Errorf("%w: summary must explain what changed in 1 to 8000 UTF-8 bytes, without NUL", ErrInvalid)
	}

	if !submissionHarness.MatchString(m.Harness) {
		return fmt.Errorf("%w: harness must be a 2 to 40 character lowercase ID such as omp", ErrInvalid)
	}

	return nil
}

func (m *Manifest) validateSource(fail func(string, ...any)) {
	if strings.TrimSpace(m.Source.Repository) == "" {
		fail("source.repository is required")
	}

	if !IsGitObject(m.Source.Commit) {
		fail("source.commit must be 40 lowercase hex")
	}

	if m.Source.Base != "" && !IsGitObject(m.Source.Base) {
		fail("source.base must be 40 lowercase hex")
	}

	seen := make(map[string]struct{}, len(m.Source.Covered))

	for i, c := range m.Source.Covered {
		if !isRelativePath(c.Path) && c.Path != "." {
			fail("source.covered[%d].path must be a clean relative path", i)
		}

		if !IsGitObject(c.Tree) {
			fail("source.covered[%d].tree must be 40 lowercase hex", i)
		}

		if _, dup := seen[c.Path]; dup {
			fail("source.covered[%d].path is listed twice", i)
		}

		seen[c.Path] = struct{}{}
	}
}

func (m *Manifest) validateCaptures(fail func(string, ...any)) {
	seen := make(map[[3]string]struct{}, len(m.Captures))

	for i, c := range m.Captures {
		if !isSide(c.Side) {
			fail("captures[%d].side must be before or after", i)
		}

		if c.Viewport == "" || c.Theme == "" {
			fail("captures[%d] needs a viewport and a theme", i)
		}

		if c.Width <= 0 || c.Height <= 0 {
			fail("captures[%d] needs a positive width and height", i)
		}

		if !IsArtifact(c.Artifact) {
			fail("captures[%d].artifact must be sha256:<64 lowercase hex>", i)
		}

		key := [3]string{c.Side, c.Viewport, c.Theme}
		if _, dup := seen[key]; dup {
			fail("captures[%d] repeats side, viewport and theme", i)
		}

		seen[key] = struct{}{}
	}
}

func (m *Manifest) validateMockups(fail func(string, ...any)) {
	names := make(map[[2]string]struct{}, len(m.Mockups))

	for i, mockup := range m.Mockups {
		if !isSide(mockup.Side) {
			fail("mockups[%d].side must be before or after", i)
		}

		if mockup.Name == "" || strings.ContainsAny(mockup.Name, "/\\") {
			fail("mockups[%d].name must be a non-empty name without slashes", i)
		}

		key := [2]string{mockup.Side, mockup.Name}
		if _, dup := names[key]; dup {
			fail("mockups[%d] repeats a side and name", i)
		}

		names[key] = struct{}{}

		if len(mockup.Files) == 0 {
			fail("mockups[%d] has no files", i)
		}

		paths := make(map[string]struct{}, len(mockup.Files))

		for j, f := range mockup.Files {
			if !isRelativePath(f.Path) {
				fail("mockups[%d].files[%d].path must be a clean relative path", i, j)
			}

			if !IsArtifact(f.Artifact) {
				fail("mockups[%d].files[%d].artifact must be sha256:<64 lowercase hex>", i, j)
			}

			if _, dup := paths[f.Path]; dup {
				fail("mockups[%d].files[%d].path is listed twice", i, j)
			}

			paths[f.Path] = struct{}{}
		}

		if _, ok := paths[mockup.Entry]; !ok {
			fail("mockups[%d].entry must be one of its files", i)
		}
	}
}

func isSide(s string) bool { return s == SideBefore || s == SideAfter }

// isRelativePath accepts a clean, slash-separated relative path that stays
// inside its root.
func isRelativePath(p string) bool {
	return p != "" && p != "." && !strings.ContainsAny(p, "\\\x00") && path.Clean(p) == p &&
		!strings.HasPrefix(p, "/") && p != ".." && !strings.HasPrefix(p, "../")
}

// IsArtifact reports whether ref is "sha256:" followed by 64 lowercase hex.
func IsArtifact(ref string) bool {
	return strings.HasPrefix(ref, ArtifactPrefix) && IsSHA256(ref[len(ArtifactPrefix):])
}

// IsSHA256 reports whether s is 64 lowercase hex digits.
func IsSHA256(s string) bool { return len(s) == 64 && isLowerHex(s) }

// IsGitObject reports whether s is a 40-hex-digit lowercase git object ID.
func IsGitObject(s string) bool { return len(s) == 40 && isLowerHex(s) }

// IsProposalID reports whether s matches [a-z0-9][a-z0-9-]{0,79}.
func IsProposalID(s string) bool {
	if s == "" || len(s) > 80 || s[0] == '-' {
		return false
	}

	for i := range len(s) {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}

	return true
}

// IsUUID reports whether s is a UUID in its canonical lowercase text form.
func IsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}

	for i := range len(s) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}

			continue
		}

		if !isLowerHex(s[i : i+1]) {
			return false
		}
	}

	return true
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}
