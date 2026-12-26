package registry

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	maxBundleManifest = 1 << 20
	maxBundleArchive  = 16 << 20
	maxBundlePayload  = 10 << 20
	tarMediaType      = "application/x-tar"
	githubSourceBase  = "https://github.com/"
)

var (
	githubRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)
	sha256Hex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type bundleSource struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type bundleVersion struct {
	ID     string `json:"id"`
	Commit string `json:"commit"`
	Path   string `json:"path"`
}

type resolveVersion struct {
	bundleVersion
	CommitID  string `json:"commit_id"`
	SourceID  string `json:"source_id"`
	SkillID   string `json:"skill_id"`
	AgentID   string `json:"agent_id"`
	SkillPath string `json:"skill_path"`
	Name      string `json:"name"`
	Layout    string `json:"layout"`
	State     string `json:"state"`
	// Reasons is nil from a Registry that decides whole commits.
	Reasons []Reason `json:"reasons"`
	Floor   struct {
		Passed  bool     `json:"passed"`
		Reasons []Reason `json:"reasons"`
	} `json:"floor"`
	Dependencies []json.RawMessage `json:"dependencies"`
	// Identity is nil from a Registry that does not check publishers.
	Identity *Identity `json:"identity"`
	// Advice is nil from a Registry whose skills no model reads, and for an
	// agent or a skill the workspace published itself.
	Advice *Advice `json:"advice"`
}

// refusal is why the Registry would not serve the version, or nil when it may
// serve it or did not say why not.
func (v *resolveVersion) refusal() *Refusal {
	reasons := v.Reasons
	if len(reasons) == 0 {
		reasons = v.Floor.Reasons
	}

	switch {
	case v.State == stateRejected, !v.Floor.Passed && len(reasons) != 0:
		return newRefusal(stateRejected, reasons, "")
	case v.Reasons != nil && unapproved(v.State):
		return newRefusal(v.State, reasons, "")
	default:
		return nil
	}
}

// selectName is the name the version is selected by. One refused for its
// header can have none: then a skill goes by its folder.
func (v *resolveVersion) selectName() string {
	if v.Name == "" && !v.Floor.Passed && v.SkillPath != "" {
		return path.Base(path.Dir(v.SkillPath))
	}

	return v.Name
}

type resolveResult struct {
	Source bundleSource `json:"source"`
	Commit struct {
		ID       string `json:"id"`
		SourceID string `json:"source_id"`
		Commit   string `json:"commit"`
	} `json:"commit"`
	Skills          []resolveVersion `json:"skills"`
	Agents          []resolveVersion `json:"agents"`
	SkillsTruncated bool             `json:"skills_truncated"`
	AgentsTruncated bool             `json:"agents_truncated"`
}

type bundleFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Role    string `json:"role"`
	Harness string `json:"harness"`
	data    []byte
	mode    fs.FileMode
}

type bundleManifest struct {
	Kind         string            `json:"kind"`
	Name         string            `json:"name"`
	Source       bundleSource      `json:"source"`
	Version      bundleVersion     `json:"version"`
	Layout       string            `json:"layout"`
	ClosureValid bool              `json:"closure_valid"`
	Dependencies []json.RawMessage `json:"dependencies"`
	Files        []bundleFile      `json:"files"`
}

// Bundle is the verified content of one exact artifact version from the Registry.
type Bundle struct {
	manifest bundleManifest
	identity *Identity
	advice   *Advice
}

// Identity is who published the version; nil when the Registry does not say.
func (b *Bundle) Identity() *Identity { return b.identity }

// Advice is what the version does; nil when the Registry does not say.
func (b *Bundle) Advice() *Advice { return b.advice }

// Commit returns the exact commit selected by the Registry.
func (b *Bundle) Commit() string { return b.manifest.Version.Commit }

// GitHubRepo reports whether repo is an unqualified GitHub owner/repo source.
func GitHubRepo(repo string) bool {
	return githubRepo.MatchString(repo) && !strings.HasSuffix(repo, ".git") && !strings.HasSuffix(repo, ".")
}

// ResolveBundle resolves a GitHub repository through the Registry and downloads
// a named artifact by exact version. It never contacts the upstream repository.
func (c *Client) ResolveBundle(ctx context.Context, repo, kind, name string) (*Bundle, error) {
	if !GitHubRepo(repo) || !ValidName(name) || kind != KindAgent && kind != KindSkill {
		return nil, exit.New(exit.Usage, "use one GitHub owner/repo and one artifact name")
	}

	source := githubSourceBase + repo

	request, err := sonic.Marshal(struct {
		URL string `json:"url"`
	}{URL: source})
	if err != nil {
		return nil, err
	}

	var result resolveResult

	err = c.bundleRequest(ctx, http.MethodPost, "/v1/sources/resolve", "application/json", request,
		func(body io.Reader) error { return readResolve(body, &result) })
	if err != nil {
		return nil, err
	}

	return c.downloadResolvedBundle(ctx, &result, source, kind, name)
}

func readResolve(body io.Reader, result *resolveResult) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxResolveResponse+1))
	if err != nil || len(raw) > maxResolveResponse || sonic.Unmarshal(raw, result) != nil {
		return invalidBundle("invalid source resolve response")
	}

	return nil
}

// Resolve can list 100 versions of each kind including agent metadata.
const maxResolveResponse = 16 << 20

func (c *Client) downloadResolvedBundle(
	ctx context.Context, result *resolveResult, source, kind, name string,
) (*Bundle, error) {
	if result.Source.URL != source || !validBundleID(result.Source.ID) ||
		result.Commit.SourceID != result.Source.ID || !validBundleID(result.Commit.ID) ||
		!commitID.MatchString(result.Commit.Commit) {
		return nil, invalidBundle("resolved source or commit did not match")
	}

	versions, truncated := result.Skills, result.SkillsTruncated
	if kind == KindAgent {
		versions, truncated = result.Agents, result.AgentsTruncated
	}

	if truncated {
		return nil, exit.New(exit.Blocked, "this preview cannot select from a truncated Registry resolve result")
	}

	selected, err := selectVersion(versions, kind, name)
	if err != nil {
		return nil, err
	}

	bundle, err := c.downloadBundle(ctx, result, selected, kind, name)
	if err != nil {
		return nil, err
	}

	bundle.identity, bundle.advice = selected.Identity, selected.Advice

	return bundle, nil
}

// selectVersion is the one version called name that the Registry may serve,
// or else why it does not serve it: a pending version before a refused one,
// as it can still be approved.
func selectVersion(versions []resolveVersion, kind, name string) (*resolveVersion, error) {
	var (
		selected *resolveVersion
		refused  *Refusal
	)

	for i := range versions {
		version := &versions[i]
		if version.selectName() != name {
			continue
		}

		refusal := version.refusal()

		switch {
		case refusal != nil:
			if refused == nil || refused.State != statePending && refusal.State == statePending {
				refused = refusal
			}
		case !version.Floor.Passed:
			// The Registry did not say why.
		case selected != nil:
			return nil, exit.New(exit.Conflict, "multiple Registry artifacts matched the selected name")
		default:
			selected = version
		}
	}

	if selected != nil {
		return selected, nil
	}

	if refused != nil {
		refused.Kind, refused.Name = kind, name

		return nil, refused
	}

	return nil, exit.New(exit.NotFound, "the Registry did not resolve an eligible artifact with that name")
}

func (c *Client) downloadBundle(
	ctx context.Context, result *resolveResult, selected *resolveVersion, kind, name string,
) (*Bundle, error) {
	artifactID := selected.SkillID
	if kind == KindSkill {
		selected.Path = selected.SkillPath
	} else {
		artifactID = selected.AgentID
		if selected.SourceID != result.Source.ID {
			return nil, invalidBundle("resolved agent source did not match")
		}
	}

	if !validBundleID(artifactID) || !validBundleID(selected.ID) || !bundlePath(selected.Path) ||
		selected.CommitID != result.Commit.ID || selected.Commit != result.Commit.Commit {
		return nil, invalidBundle("resolved artifact's version did not match the source commit")
	}

	expected := bundleManifest{
		Kind: kind, Name: name, Source: result.Source, Version: selected.bundleVersion,
		Layout: selected.Layout,
	}
	bundle := &Bundle{}
	endpoint := "/v1/" + kind + "s/" + artifactID + "/content?version=" + selected.ID + "&format=tar"

	err := c.bundleRequest(ctx, http.MethodGet, endpoint, tarMediaType, nil, func(body io.Reader) error {
		return bundle.decode(body, expected)
	})
	if err != nil {
		if refusal, ok := errors.AsType[*Refusal](err); ok {
			refusal.Kind, refusal.Name = kind, name
		}

		return nil, err
	}

	if kind == KindAgent && (!bundle.manifest.ClosureValid || bundle.manifest.Dependencies == nil ||
		len(bundle.manifest.Dependencies) != 0 || len(selected.Dependencies) != 0) {
		return nil, exit.New(exit.Blocked, "this preview installs only agents with a verified empty dependency closure")
	}

	return bundle, nil
}

func (c *Client) bundleRequest(ctx context.Context, method, endpoint, media string, data []byte,
	consume func(io.Reader) error,
) error {
	status, err := c.authenticated(ctx, func(credential []byte) (int, error) {
		return c.bundleAttempt(ctx, method, endpoint, media, data, credential, consume)
	})

	return c.bundleStatus(status, err)
}

func (c *Client) bundleStatus(status int, err error) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return exit.New(
			exit.Auth,
			fmt.Sprintf("the hepos Registry refused this install (HTTP %d); %s", status, c.Remedy),
		)
	case http.StatusNotFound:
		if refusal, ok := errors.AsType[*Refusal](err); ok {
			return refusal
		}

		return exit.New(exit.NotFound, "the Registry could not serve that approved artifact version")
	case http.StatusUnprocessableEntity:
		return exit.New(exit.Blocked, "the Registry could not provide its content for this install")
	default:
		return err
	}
}

func (c *Client) bundleAttempt(ctx context.Context, method, endpoint, media string, data, credential []byte,
	consume func(io.Reader) error,
) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.API+endpoint, bytes.NewReader(data))
	if err != nil {
		return 0, invalidBundle("could not form the Registry request")
	}

	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	req.Header.Set("Accept", media)
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("Authorization", "Bearer "+string(credential))
	req.Header.Set("User-Agent", c.UserAgent)
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}

		return 0, invalidBundle("could not reach the Registry")
	}

	defer resp.Body.Close() //nolint:errcheck // Read-only HTTP response body.

	status := resp.StatusCode
	if status == http.StatusNotFound && media == tarMediaType {
		if refusal := readRefusal(resp.Body); refusal != nil {
			return status, refusal
		}
	}

	if status != http.StatusOK && (method != http.MethodPost || status != http.StatusCreated) {
		return status, fmt.Errorf("install through hepos Registry: HTTP %d", status)
	}

	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != media {
		return status, invalidBundle("unexpected Registry response format")
	}

	if media == tarMediaType && resp.ContentLength > maxBundleArchive {
		return status, invalidBundle("Registry archive is too large")
	}

	return status, consume(resp.Body)
}

func (b *Bundle) decode(body io.Reader, expected bundleManifest) error {
	limit := &io.LimitedReader{R: body, N: maxBundleArchive + 1}
	archive := tar.NewReader(limit)

	header, err := archive.Next()
	if err != nil || !regularTar(header) || header.Name != "manifest.json" || header.Size > maxBundleManifest {
		return invalidBundle("archive must begin with a bounded manifest.json file")
	}

	raw := make([]byte, header.Size)
	if _, err = io.ReadFull(archive, raw); err != nil || sonic.Unmarshal(raw, &b.manifest) != nil {
		return invalidBundle("archive manifest is invalid")
	}

	m := &b.manifest
	if m.Kind != expected.Kind || m.Name != expected.Name || m.Source != expected.Source ||
		m.Version != expected.Version || m.Layout != expected.Layout || len(m.Files) == 0 {
		return invalidBundle("archive manifest does not match the resolved artifact")
	}

	lastSize, err := decodeFiles(archive, m.Kind, m.Files)
	if err != nil {
		return err
	}

	before := limit.N
	if _, err = archive.Next(); !errors.Is(err, io.EOF) || before-limit.N != 2*512+tarPadding(lastSize) {
		return invalidBundle("invalid archive end or unlisted file")
	}

	var extra [1]byte
	if _, err = io.ReadFull(limit, extra[:]); !errors.Is(err, io.EOF) || limit.N <= 0 {
		return invalidBundle("archive is too large or has trailing data")
	}

	return nil
}

func tarPadding(size int64) int64 { return (512 - size%512) % 512 }

func regularTar(header *tar.Header) bool {
	if header.Typeflag != tar.TypeReg || header.Size < 0 || header.Linkname != "" {
		return false
	}

	for key := range header.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return false
		}
	}

	return true
}

type bundleMember struct {
	bindings []int
	read     bool
}

func decodeFiles(archive *tar.Reader, kind string, files []bundleFile) (int64, error) {
	members, err := indexBundleMembers(kind, files)
	if err != nil {
		return 0, err
	}

	var lastSize int64

	for range members {
		header, err := archive.Next()
		if err != nil || !regularTar(header) || header.Mode != 0o644 && header.Mode != 0o755 {
			return 0, invalidBundle("expected a regular archive file")
		}

		name, prefixed := strings.CutPrefix(header.Name, "files/")

		member := members[strings.ToLower(name)]
		if !prefixed || member == nil || member.read {
			return 0, invalidBundle("archive file differs from the manifest")
		}

		file := &files[member.bindings[0]]
		if file.Path != name || file.Size != header.Size {
			return 0, invalidBundle("archive file differs from the manifest")
		}

		data := make([]byte, file.Size)
		if _, err = io.ReadFull(archive, data); err != nil || !matchesSHA256(file.SHA256, data) {
			return 0, invalidBundle("archive file did not match its SHA-256")
		}

		mode := fs.FileMode(0o644)
		if header.Mode == 0o755 {
			mode = 0o755
		}

		for _, i := range member.bindings {
			files[i].data, files[i].mode = data, mode
		}

		member.read, lastSize = true, file.Size
	}

	return lastSize, nil
}

func matchesSHA256(want string, data []byte) bool {
	sum := sha256.Sum256(data)

	var encoded [sha256.Size * 2]byte

	hex.Encode(encoded[:], sum[:])

	return want == string(encoded[:])
}

func indexBundleMembers(kind string, files []bundleFile) (map[string]*bundleMember, error) {
	remaining := int64(maxBundlePayload)
	members := make(map[string]*bundleMember, len(files))

	for i := range files {
		file := &files[i]

		if !bundlePath(file.Path) || file.Size < 0 || !sha256Hex.MatchString(file.SHA256) ||
			!validBundleRole(kind, file) {
			return nil, invalidBundle("invalid manifest file")
		}

		key := strings.ToLower(file.Path)

		if m := members[key]; m != nil {
			if !validAdditionalBinding(files, m.bindings, file) {
				return nil, invalidBundle("duplicate or conflicting manifest file")
			}

			m.bindings = append(m.bindings, i)

			continue
		}

		if file.Size > remaining {
			return nil, invalidBundle("archive payload is too large")
		}

		remaining -= file.Size
		members[key] = &bundleMember{bindings: []int{i}}
	}

	directories := make(map[string]string)

	for _, member := range members {
		for dir := path.Dir(files[member.bindings[0]].Path); dir != "."; dir = path.Dir(dir) {
			folded := strings.ToLower(dir)
			if members[folded] != nil {
				return nil, invalidBundle("archive names a file as a parent directory")
			}

			if known, ok := directories[folded]; ok {
				if dir != known {
					return nil, invalidBundle("archive contains ambiguous parent directory names")
				}

				break
			}

			directories[folded] = dir
		}
	}

	return members, nil
}

func validBundleRole(kind string, file *bundleFile) bool {
	if kind == KindSkill {
		return file.Role == "" && file.Harness == ""
	}

	switch file.Role {
	case "portable", "manifest", "ignore", "license":
		return file.Harness == ""
	case "variant":
		switch file.Harness {
		case "claude", "opencode", "codex", "copilot", "cursor", "gemini", "omp":
			return true
		}
	}

	return false
}

func validAdditionalBinding(files []bundleFile, indices []int, additional *bundleFile) bool {
	if additional.Role == "" {
		return false
	}

	for _, i := range indices {
		f := &files[i]
		if f.Role == "" || f.Path != additional.Path || f.Size != additional.Size || f.SHA256 != additional.SHA256 ||
			f.Role == additional.Role && f.Harness == additional.Harness {
			return false
		}
	}

	return true
}

func bundlePath(name string) bool {
	if len(name) > 4096 || name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") ||
		strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return false
	}

	for segment := range strings.SplitSeq(name, "/") {
		if len(segment) > 255 || strings.EqualFold(segment, ".git") ||
			strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return false
		}
	}

	return true
}

func validBundleID(id string) bool {
	return entryID.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

func invalidBundle(reason string) error { return exit.New(exit.Failure, "Registry bundle: "+reason) }
