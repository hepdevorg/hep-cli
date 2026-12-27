// Package manifest defines hepa.manifest/v1 documents and their revision and evidence hashes.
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

	// RoleCapture and RoleMockup are the evidence roles.
	RoleCapture = "capture"
	RoleMockup  = "mockup"

	// SideBefore and SideAfter are the two sides of a visual change.
	SideBefore = "before"
	SideAfter  = "after"

	// BundleManifest is the manifest's file name in a local bundle.
	BundleManifest = "manifest.json"
	// MaxSize bounds a manifest document, the api plane's request body limit.
	MaxSize = 1 << 20
)

// ErrInvalid is returned for a manifest that is not a valid
// hepa.manifest/v1 document.
var ErrInvalid = errors.New("manifest: invalid hepa.manifest/v1 document")

var (
	submissionHarness = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)
	optionID          = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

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
		Options     []Option   `json:"options,omitempty"`
		Screens     []Screen   `json:"screens,omitempty"`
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

	// Option is one named alternative, in review order. IDs are revision-local.
	Option struct {
		ID          string `json:"id"`
		Label       string `json:"label"`
		Description string `json:"description,omitempty"`
	}

	// Screen is one of several screens a revision changes, in review order.
	// Each has its own evidence, both sides, and is decided on its own; with
	// options, an approval of it chooses one of its designs.
	Screen struct {
		ID          string   `json:"id"`
		Label       string   `json:"label"`
		Description string   `json:"description,omitempty"`
		Options     []Option `json:"options,omitempty"`
	}

	// Capture is one screenshot of one side at one viewport and theme.
	Capture struct {
		Side     string `json:"side"`
		OptionID string `json:"option_id,omitempty"`
		ScreenID string `json:"screen_id,omitempty"`
		Viewport string `json:"viewport"`
		Theme    string `json:"theme"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		Label    string `json:"label,omitempty"`
		Artifact string `json:"artifact"`
		// Parts references what is where on the screenshot (application/json):
		// a guide for pointing at it, which the evidence digest leaves out.
		Parts string `json:"parts,omitempty"`
	}

	// Mockup is one interactive static bundle of one side.
	Mockup struct {
		Side     string       `json:"side"`
		OptionID string       `json:"option_id,omitempty"`
		ScreenID string       `json:"screen_id,omitempty"`
		Name     string       `json:"name"`
		Entry    string       `json:"entry"`
		Files    []MockupFile `json:"files"`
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

	// EvidenceEntry is one element of the evidence digest's list. Only
	// option_id and screen_id are optional. A capture has role "capture" and an empty
	// path; a mockup file has role "mockup", an empty viewport and theme,
	// and the path "<mockup name>/<file path>".
	EvidenceEntry struct {
		Role     string `json:"role"`
		Side     string `json:"side"`
		OptionID string `json:"option_id,omitempty"`
		ScreenID string `json:"screen_id,omitempty"`
		Viewport string `json:"viewport"`
		Theme    string `json:"theme"`
		Path     string `json:"path"`
		Artifact string `json:"artifact"`
		// Entry marks the mockup file reviewers see (the mockup's entry).
		Entry bool `json:"entry"`
	}
)

// Parse decodes a manifest document exactly (jcs.Unmarshal: I-JSON, and no
// member Manifest does not encode exactly, so unknown, differently cased,
// duplicated and empty optional members are refused and every member the
// revision hash covers is one this schema defines) and validates it.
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

// Evidence returns the evidence digest's entries in their canonical order:
// ascending by role, side, option ID, screen ID, viewport, theme, path, then artifact, comparing
// bytes.
func (m *Manifest) Evidence() []EvidenceEntry {
	n := len(m.Captures)
	for _, mockup := range m.Mockups {
		n += len(mockup.Files)
	}

	entries := make([]EvidenceEntry, 0, n)

	for _, c := range m.Captures {
		entries = append(entries, EvidenceEntry{
			Role:     RoleCapture,
			Side:     c.Side,
			OptionID: c.OptionID,
			ScreenID: c.ScreenID,
			Viewport: c.Viewport,
			Theme:    c.Theme,
			Artifact: c.Artifact,
		})
	}

	for _, mockup := range m.Mockups {
		for _, f := range mockup.Files {
			entries = append(entries, EvidenceEntry{
				Role: RoleMockup, Side: mockup.Side, OptionID: mockup.OptionID, ScreenID: mockup.ScreenID,
				Path: mockup.Name + "/" + f.Path, Artifact: f.Artifact, Entry: f.Path == mockup.Entry,
			})
		}
	}

	slices.SortFunc(entries, func(a, b EvidenceEntry) int {
		for _, pair := range [...][2]string{
			{a.Role, b.Role},
			{a.Side, b.Side},
			{a.OptionID, b.OptionID},
			{a.ScreenID, b.ScreenID},
			{a.Viewport, b.Viewport},
			{a.Theme, b.Theme},
			{a.Path, b.Path},
			{a.Artifact, b.Artifact},
		} {
			if c := strings.Compare(pair[0], pair[1]); c != 0 {
				return c
			}
		}

		return 0
	})

	return entries
}

// EvidenceDigest is SHA-256(JCS(Evidence())) in lowercase hex. It changes
// when a capture, mockup file or option association changes. The revision
// hash separately binds the ordered options and their human-readable text.
func (m *Manifest) EvidenceDigest() (string, error) {
	canonical, err := jcs.Marshal(m.Evidence())
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(canonical)

	return hex.EncodeToString(sum[:]), nil
}

// Artifacts returns the hex SHA-256 of every artifact the manifest
// references (diff, captures and their parts, mockup files), sorted and
// without duplicates.
func (m *Manifest) Artifacts() []string {
	refs := make([]string, 0, 1+len(m.Captures))
	if m.Diff != nil {
		refs = append(refs, m.Diff.Artifact)
	}

	for _, c := range m.Captures {
		refs = append(refs, c.Artifact)
		if c.Parts != "" {
			refs = append(refs, c.Parts)
		}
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

// BundleArtifactPath is where a local bundle (the CLI's capture output)
// stores the artifact with the given hex SHA-256, relative to the bundle
// root; the manifest is at BundleManifest.
func BundleArtifactPath(sha256Hex string) string { return "artifacts/sha256/" + sha256Hex }

// ViewPath is the path of this capture on the user content host.
func (c *Capture) ViewPath() string {
	return "captures/" + evidenceSide(c.Side, c.ScreenID, c.OptionID) + "/" + c.Viewport + "/" + c.Theme + ".png"
}

// ViewPrefix scopes a viewing grant to this mockup's files.
func (m *Mockup) ViewPrefix() string {
	return "mockups/" + evidenceSide(m.Side, m.ScreenID, m.OptionID) + "/" + m.Name + "/"
}

func evidenceSide(side, screen, option string) string {
	if screen != "" {
		side += "/" + screen
	}

	if option != "" {
		side += "/" + option
	}

	return side
}

// ScreenEvidence is what a reviewer of one screen saw, for its design option
// ("" for a screen without several): the screen's entries of Evidence.
func (m *Manifest) ScreenEvidence(screen, option string) []EvidenceEntry {
	return slices.DeleteFunc(m.Evidence(), func(e EvidenceEntry) bool {
		return e.ScreenID != screen || e.Side == SideAfter && e.OptionID != option
	})
}

// HasDesign reports whether screen exists and option is one of its designs,
// or "" when it has only one.
func (m *Manifest) HasDesign(screen, option string) bool {
	for _, s := range m.Screens {
		if s.ID != screen {
			continue
		}

		if len(s.Options) == 0 {
			return option == ""
		}

		return slices.ContainsFunc(s.Options, func(o Option) bool { return o.ID == option })
	}

	return false
}

// HasChoice reports whether an approval of this revision chooses a design.
func (m *Manifest) HasChoice() bool {
	return len(m.Options) != 0 || slices.ContainsFunc(m.Screens, func(s Screen) bool { return len(s.Options) != 0 })
}

// Validate checks the structure every hepa.manifest/v1 document must have.
// Type-specific submission rules (matched visual captures, media types,
// size caps) belong to the api.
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

	optionsErr := ValidateOptions(m.Options)
	if optionsErr == nil {
		optionsErr = ValidateScreens(m.Screens)
	}

	if optionsErr == nil && m.Options != nil && m.Screens != nil {
		optionsErr = fmt.Errorf("%w: options belong to a screen when there are screens", ErrInvalid)
	}

	if optionsErr != nil {
		fail("%s", strings.TrimPrefix(optionsErr.Error(), ErrInvalid.Error()+": "))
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

	if optionsErr == nil {
		m.validateCaptures(fail)
		m.validateMockups(fail)
	}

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

	size := len(m.Source.Commit)
	if !IsGitObject(m.Source.Commit) {
		fail("source.commit must be 40 or 64 lowercase hex")

		size = 0
	}

	if m.Source.Base != "" {
		if problem := gitObjectProblem(m.Source.Base, size); problem != "" {
			fail("source.base %s", problem)
		}
	}

	seen := make(map[string]struct{}, len(m.Source.Covered))

	for i, c := range m.Source.Covered {
		if !isRelativePath(c.Path) && c.Path != "." {
			fail("source.covered[%d].path must be a clean relative path", i)
		}

		if problem := gitObjectProblem(c.Tree, size); problem != "" {
			fail("source.covered[%d].tree %s", i, problem)
		}

		if _, dup := seen[c.Path]; dup {
			fail("source.covered[%d].path is listed twice", i)
		}

		seen[c.Path] = struct{}{}
	}
}

// gitObjectProblem is why id cannot stand beside a source.commit of size
// digits (0 when that is invalid itself), "" when it can: a repository has one
// object format, so its object IDs have one length.
func gitObjectProblem(id string, size int) string {
	switch {
	case !IsGitObject(id):
		return "must be 40 or 64 lowercase hex"
	case size != 0 && len(id) != size:
		return "must have the same length as source.commit"
	default:
		return ""
	}
}

// IsOptionID reports whether id can name an option in a manifest.
func IsOptionID(id string) bool { return optionID.MatchString(id) }

// ValidateOptions checks the ordered alternatives before evidence is collected.
// A nil slice means an ordinary revision.
func ValidateOptions(options []Option) error {
	if options == nil {
		return nil
	}

	if len(options) < 2 || len(options) > 6 {
		return fmt.Errorf("%w: options must contain 2 to 6 alternatives", ErrInvalid)
	}

	for i, opt := range options {
		if !IsOptionID(opt.ID) {
			return fmt.Errorf("%w: options[%d].id must match %s", ErrInvalid, i, optionID)
		}

		if !validLabel(opt.Label) {
			return fmt.Errorf(
				"%w: options[%d].label must be trimmed text of 1 to 80 UTF-8 bytes without NUL",
				ErrInvalid,
				i,
			)
		}

		if !validDescription(opt.Description) {
			return fmt.Errorf("%w: options[%d].description must be at most 512 UTF-8 bytes without NUL", ErrInvalid, i)
		}

		for _, previous := range options[:i] {
			if opt.ID == previous.ID || strings.EqualFold(opt.Label, previous.Label) {
				return fmt.Errorf("%w: options[%d] repeats an option ID or label", ErrInvalid, i)
			}
		}
	}

	return nil
}

func validLabel(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && len(s) <= 80 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validDescription(s string) bool {
	return len(s) <= 512 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// MaxScreens bounds the screens of one revision.
const MaxScreens = 12

// ValidateScreens checks the ordered screens before evidence is collected.
// A nil slice means a revision of one screen.
func ValidateScreens(screens []Screen) error {
	if screens == nil {
		return nil
	}

	if len(screens) < 2 || len(screens) > MaxScreens {
		return fmt.Errorf("%w: screens must contain 2 to %d screens", ErrInvalid, MaxScreens)
	}

	for i, s := range screens {
		switch {
		case !IsOptionID(s.ID):
			return fmt.Errorf("%w: screens[%d].id must match %s", ErrInvalid, i, optionID)
		case !validLabel(s.Label):
			return fmt.Errorf("%w: screens[%d].label must be trimmed text of 1 to 80 UTF-8 bytes without NUL",
				ErrInvalid, i)
		case !validDescription(s.Description):
			return fmt.Errorf("%w: screens[%d].description must be at most 512 UTF-8 bytes without NUL", ErrInvalid, i)
		}

		if err := ValidateOptions(s.Options); err != nil {
			return fmt.Errorf("%w (screen %s)", err, s.ID)
		}

		for _, previous := range screens[:i] {
			if s.ID == previous.ID || strings.EqualFold(s.Label, previous.Label) {
				return fmt.Errorf("%w: screens[%d] repeats a screen ID or label", ErrInvalid, i)
			}
		}
	}

	return nil
}

// HasOption reports whether this revision offers id as a choice.
func (m *Manifest) HasOption(id string) bool {
	for _, opt := range m.Options {
		if opt.ID == id {
			return true
		}
	}

	return false
}

func (m *Manifest) validAssociation(side, screen, id string) bool {
	if len(m.Screens) != 0 {
		if side == SideAfter {
			return m.HasDesign(screen, id)
		}

		return id == "" && slices.ContainsFunc(m.Screens, func(s Screen) bool { return s.ID == screen })
	}

	if screen != "" {
		return false
	}

	if side == SideAfter && len(m.Options) != 0 {
		return m.HasOption(id)
	}

	return id == ""
}

func (m *Manifest) validateCaptures(fail func(string, ...any)) {
	seen := make(map[[5]string]struct{}, len(m.Captures))

	for i, c := range m.Captures {
		if !isSide(c.Side) {
			fail("captures[%d].side must be before or after", i)
		}

		if !m.validAssociation(c.Side, c.ScreenID, c.OptionID) {
			fail(
				"captures[%d].screen_id must name a declared screen, and .option_id a declared option only on its after evidence",
				i,
			)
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

		if c.Parts != "" && !IsArtifact(c.Parts) {
			fail("captures[%d].parts must be sha256:<64 lowercase hex>", i)
		}

		key := [5]string{c.Side, c.ScreenID, c.OptionID, c.Viewport, c.Theme}
		if _, dup := seen[key]; dup {
			fail("captures[%d] repeats side, screen, option, viewport and theme", i)
		}

		seen[key] = struct{}{}
	}
}

func (m *Manifest) validateMockups(fail func(string, ...any)) {
	names := make(map[[3]string]struct{}, len(m.Mockups))

	for i, mockup := range m.Mockups {
		if !isSide(mockup.Side) {
			fail("mockups[%d].side must be before or after", i)
		}

		if !m.validAssociation(mockup.Side, mockup.ScreenID, mockup.OptionID) {
			fail(
				"mockups[%d].screen_id must name a declared screen, and .option_id a declared option only on its after evidence",
				i,
			)
		}

		if mockup.Name == "" || strings.ContainsAny(mockup.Name, "/\\") {
			fail("mockups[%d].name must be a non-empty name without slashes", i)
		}

		key := [3]string{mockup.Side, mockup.ScreenID, mockup.Name}
		if m.HasChoice() {
			key[2] = mockup.OptionID
		}

		if _, dup := names[key]; dup {
			fail("mockups[%d] repeats a mockup for the same side and option", i)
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

// IsGitObject reports whether s is a full lowercase git object ID: 40 hex
// digits in a SHA-1 repository, 64 in a SHA-256 one.
func IsGitObject(s string) bool { return (len(s) == 40 || len(s) == 64) && isLowerHex(s) }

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
