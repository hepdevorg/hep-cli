package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	hepa "github.com/hepdevorg/hepos-approvals/client"
	"github.com/hepdevorg/hepos-approvals/client/manifest"

	"github.com/hepdevorg/hep-cli/internal/approvals"
	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	approvalsKey = "hep_approvalsfixturekey0123456789approvalsfixturekey0123456789approvalsfixturekey0123456789a"
	proposalID   = "checkout-redesign"
	workspaceID  = "0b7c3f2e-9d41-4c55-8a1e-2f6d7c8e9a10"
	policyID     = "5f0e8d2c-1b3a-4c7d-9e6f-a1b2c3d4e5f6"
	consoleURL   = "https://console.approvals.example"
)

// apiCall is one request the fake api received.
type apiCall struct {
	method, path, query, auth, media string
	body                             []byte
}

// approvalsFixture is a git repository with a capture bundle and a fake
// hepos Approvals api.
type approvalsFixture struct {
	t      *testing.T
	home   string
	repo   string
	bundle string
	api    *httptest.Server
	calls  chan apiCall
	// commit and tree are the capture commit and the covered path's tree.
	commit, tree string
	// blobs counts uploads; the first submission answers missing_artifacts
	// for every artifact until they are uploaded.
	blobs atomic.Int64
	// answer replaces the fake api's answer for a path ("METHOD /v1/...").
	answers map[string]string
	status  map[string]int
	// waits are the long polls' answers, in order; the last repeats.
	waits    []string
	waitCall atomic.Int64
	// key is HEP_APPROVALS_API_KEY ("" leaves it unset).
	key string
	// cwd is the working directory (the repository by default).
	cwd string
	// clock is the fake clock, advanced by each long poll's timeout.
	clock atomic.Int64
	// hang holds every long poll until the client gives up.
	hang atomic.Bool
	// browser renders `hep approvals capture`'s captures.
	browser *fakeBrowser
	// onProof runs on each build proof request, with its number (from 1).
	onProof func(n int64)
	proofs  atomic.Int64
	// hangRevision holds every revision read until the client gives up.
	hangRevision atomic.Bool
	// laterView, when set, answers every revision read after the first;
	// hangLater holds those reads until the client gives up instead.
	laterView string
	hangLater bool
	viewCall  atomic.Int64
	// vars are further environment variables, stdin the command's input.
	vars  config.Source
	stdin string
	// ring, when set, is the credential store every run shares; by default
	// each run has an empty one.
	ring memRing
	// compiled runs against the compiled profiles, without the fixture's
	// local Approvals origins.
	compiled bool
}

// artifacts of the fixture bundle: one capture, one mockup file, the diff.
var fixtureArtifacts = map[string][]byte{
	"capture": pngBytes(1280, 800, "fixture capture"),
	"mockup":  []byte("<!doctype html><p>mockup</p>"),
	"diff":    []byte("diff --git a/web/page.txt b/web/page.txt\n"),
}

// pngBytes is a PNG prelude (signature and IHDR dimensions) of width and
// height followed by tag: what the api reads of a PNG.
func pngBytes(width, height int, tag string) []byte {
	b := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")
	b = binary.BigEndian.AppendUint32(b, uint32(width))  //nolint:gosec // G115: test sizes.
	b = binary.BigEndian.AppendUint32(b, uint32(height)) //nolint:gosec // G115: test sizes.

	return append(b, tag...)
}

func sum(body []byte) string {
	digest := sha256.Sum256(body)

	return hex.EncodeToString(digest[:])
}

func newApprovalsFixture(t *testing.T) *approvalsFixture {
	t.Helper()

	f := &approvalsFixture{
		t: t, home: t.TempDir(), calls: make(chan apiCall, 256), key: approvalsKey,
		answers: map[string]string{}, status: map[string]int{},
	}
	f.repo = filepath.Join(f.home, "site")
	f.bundle = filepath.Join(f.home, "bundle")
	f.clock.Store(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC).UnixNano())

	f.mkdir(f.repo)
	f.git("init", "-q", "-b", "main")
	f.git("remote", "add", "origin", "https://github.com/acme/site.git")
	f.write(filepath.Join(f.repo, "web", "page.txt"), "first\n")
	f.write(filepath.Join(f.repo, "README"), "site\n")
	f.git("add", ".")
	f.git("commit", "-q", "-m", "first")
	f.commit = f.git("rev-parse", "HEAD")
	f.tree = f.git("rev-parse", "HEAD:web")

	f.writeBundle("")
	f.api = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.api.Close)

	return f
}

func (f *approvalsFixture) mkdir(dir string) {
	f.t.Helper()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
}

func (f *approvalsFixture) write(path, body string) {
	f.t.Helper()
	f.mkdir(filepath.Dir(path))

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// gitPath is the PATH that holds git and nothing the test did not choose.
func (f *approvalsFixture) gitPath() string {
	f.t.Helper()

	git, err := exec.LookPath("git")
	if err != nil {
		f.t.Skip("git is not installed")
	}

	return filepath.Dir(git)
}

func (f *approvalsFixture) gitEnv() []string {
	return []string{
		"HOME=" + f.home, "PATH=" + f.gitPath(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com",
	}
}

func (f *approvalsFixture) git(args ...string) string {
	f.t.Helper()

	command := exec.CommandContext(context.Background(), "git", args...) //nolint:gosec // G204: the fixture's git.
	command.Dir, command.Env = f.repo, f.gitEnv()

	out, err := command.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}

	return strings.TrimSpace(string(out))
}

// change commits new content under the covered path.
func (f *approvalsFixture) change() {
	f.t.Helper()
	f.write(filepath.Join(f.repo, "web", "page.txt"), "second\n")
	f.git("commit", "-q", "-am", "second")
}

func (f *approvalsFixture) manifest(policy string) map[string]any {
	m := map[string]any{
		"schema": "hepa.manifest/v1", "workspace_id": workspaceID, "proposal_id": proposalID,
		"type": "visual", "title": "Checkout redesign",
		"summary": "Larger pay button", "harness": "omp",
		"source": map[string]any{
			"repository": "github.com/acme/site", "commit": f.commit,
			"covered": []any{map[string]any{"path": "web", "tree": f.tree}},
		},
		"diff": map[string]any{
			"artifact": "sha256:" + sum(fixtureArtifacts["diff"]), "files": 1, "insertions": 1, "deletions": 0,
		},
		"captures": []any{map[string]any{
			"side": "after", "viewport": "desktop", "theme": "light", "width": 1280, "height": 800,
			"artifact": "sha256:" + sum(fixtureArtifacts["capture"]),
		}},
		"mockups": []any{
			map[string]any{
				"side":  "after",
				"name":  "checkout",
				"entry": "index.html",
				"files": []any{
					map[string]any{"path": "index.html", "artifact": "sha256:" + sum(fixtureArtifacts["mockup"])},
				},
			},
		},
		"capture_env": map[string]any{"tool": "hep"},
	}
	if policy != "" {
		m["policy_id"] = policy
	}

	return m
}

func (f *approvalsFixture) writeBundle(policy string) {
	f.t.Helper()

	raw, err := sonic.ConfigStd.MarshalIndent(f.manifest(policy), "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}

	f.write(filepath.Join(f.bundle, "manifest.json"), string(raw)+"\n")

	for _, body := range fixtureArtifacts {
		f.write(filepath.Join(f.bundle, "artifacts", "sha256", sum(body)), string(body))
	}
}

// revision is the bundle's current revision hash.
func (f *approvalsFixture) revision() string {
	f.t.Helper()

	b, err := approvals.OpenBundle(f.bundle)
	if err != nil {
		f.t.Fatal(err)
	}

	defer func() {
		if err := b.Close(); err != nil {
			f.t.Error(err)
		}
	}()

	return b.Revision
}

func (f *approvalsFixture) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Error(err)
	}

	f.calls <- apiCall{
		method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, auth: r.Header.Get("Authorization"),
		media: r.Header.Get("Content-Type"), body: body,
	}

	if r.Header.Get("Authorization") != "Bearer "+approvalsKey {
		f.problem(w, http.StatusUnauthorized, "unauthenticated", "")

		return
	}

	if f.hangRevision.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/revisions/") &&
		!strings.HasSuffix(r.URL.Path, "/wait") {
		<-r.Context().Done()

		return
	}

	if f.laterView != "" && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/revisions/") &&
		!strings.HasSuffix(r.URL.Path, "/wait") && f.viewCall.Add(1) > 1 {
		if f.hangLater {
			<-r.Context().Done()

			return
		}

		f.reply(w, http.StatusOK, "application/json", f.laterView)

		return
	}

	route := r.Method + " " + r.URL.Path
	if answer, ok := f.answers[route]; ok {
		code := http.StatusOK
		if status, ok := f.status[route]; ok {
			code = status
		}

		f.reply(w, code, "application/json", answer)

		return
	}

	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/blobs/"):
		if sum(body) != strings.TrimPrefix(r.URL.Path, "/v1/blobs/") {
			f.problem(w, http.StatusBadRequest, "digest_mismatch", "")

			return
		}

		// The api refuses an image/png that is not a PNG of valid dimensions.
		if _, _, ok := approvals.PNGSize(body); r.Header.Get("Content-Type") == "image/png" && !ok {
			f.problem(w, http.StatusUnprocessableEntity, "invalid_png", "")

			return
		}

		f.blobs.Add(1)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/revisions/"):
		var submission hepa.Submission

		err := sonic.Unmarshal(body, &submission)

		var m *manifest.Manifest
		if err == nil {
			m, err = manifest.Parse(submission.Manifest)
		}

		if err == nil {
			err = m.ValidateSubmission()
		}

		if err != nil {
			f.problem(w, http.StatusUnprocessableEntity, "invalid_manifest", err.Error())

			return
		}

		// Every artifact is missing until as many uploads as there are
		// artifacts have arrived.
		if artifacts := m.Artifacts(); f.blobs.Load() < int64(len(artifacts)) {
			missing := make([]string, 0, len(artifacts))
			for _, artifact := range artifacts {
				missing = append(missing, `"`+strings.TrimPrefix(artifact, manifest.ArtifactPrefix)+`"`)
			}

			f.reply(w, http.StatusUnprocessableEntity, "application/problem+json",
				`{"code":"missing_artifacts","detail":"upload","missing":[`+strings.Join(missing, ",")+`]}`)

			return
		}

		revision := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.reply(w, http.StatusCreated, "application/json",
			`{"proposal_id":"`+proposalID+`","revision":"`+revision+`","verdict":"pending","version":1}`)
	case strings.HasSuffix(r.URL.Path, "/wait"):
		if f.hang.Load() {
			<-r.Context().Done()

			return
		}

		n := int(f.waitCall.Add(1)) - 1
		answer := f.waits[min(n, len(f.waits)-1)]

		if seconds, err := strconv.Atoi(r.URL.Query().Get("timeout")); err == nil &&
			strings.Contains(answer, `"timed_out":true`) {
			f.clock.Add(int64(seconds) * int64(time.Second))
		}

		f.reply(w, http.StatusOK, "application/json", answer)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/proposals/"+proposalID+"/gate":
		f.reply(w, http.StatusOK, "application/json",
			`{"proposals":[`+f.gateEntry(proposalID, "approved", "intact")+`]}`)
	default:
		f.problem(w, http.StatusNotFound, "not_found", "no such proposal")
	}
}

func (f *approvalsFixture) problem(w http.ResponseWriter, status int, code, detail string) {
	f.reply(w, status, "application/problem+json", `{"code":"`+code+`","detail":"`+detail+`"}`)
}

func (f *approvalsFixture) reply(w http.ResponseWriter, status int, media, body string) {
	w.Header().Set("Content-Type", media)
	w.WriteHeader(status)

	if _, err := io.WriteString(w, body); err != nil { //nolint:gosec // G705: the fixture's own JSON answers.
		f.t.Error(err)
	}
}

// received drains the calls the fake api received.
func (f *approvalsFixture) received() []apiCall {
	var calls []apiCall

	for {
		select {
		case call := <-f.calls:
			calls = append(calls, call)
		default:
			return calls
		}
	}
}

func (f *approvalsFixture) run(args ...string) (stdout, stderr string, code int) {
	f.t.Helper()

	var out, errs bytes.Buffer

	source := config.Source{
		"HOME": f.home, "PATH": f.gitPath(), "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull,
	}
	if f.key != "" {
		source["HEP_APPROVALS_API_KEY"] = f.key
	}

	for name, value := range f.vars {
		source[name] = value
	}

	ring := f.ring
	if ring.secrets == nil {
		ring = memRing{secrets: map[string]string{}}
	}

	cwd := f.repo
	if f.cwd != "" {
		cwd = f.cwd
	}

	env := &cli.Env{
		Stdin:       strings.NewReader(f.stdin),
		Stdout:      &out,
		Stderr:      &errs,
		Source:      source,
		AccountHome: source["HOME"],
		Keyring:     ring,
		Terminal:    func(any) bool { return false },
		Getwd:       func() (string, error) { return cwd, nil },
		Approvals: &cli.ApprovalsHooks{
			HTTP:    f.api.Client(),
			Now:     func() time.Time { return time.Unix(0, f.clock.Load()) },
			Browser: f.launchBrowser,
		},
	}

	if !f.compiled {
		env.Gateway = &cli.GatewayHooks{Profile: func(name string) (gateway.Profile, error) {
			profile, err := gateway.LookupProfile(name)
			profile.ApprovalsAPI, profile.ApprovalsConsole = f.api.URL, consoleURL

			return profile, err
		}}
	}

	code = cli.Execute(context.Background(), env, qaTestArgs(args))

	if strings.Contains(out.String()+errs.String(), approvalsKey) {
		f.t.Fatalf("the api key was printed:\n%s\n%s", out.String(), errs.String())
	}

	return out.String(), errs.String(), code
}

func decodeJSON(t *testing.T, text string) map[string]any {
	t.Helper()

	var value map[string]any
	if err := sonic.UnmarshalString(text, &value); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, text)
	}

	return value
}

func TestApprovalsProposeUploadsMissingArtifactsAndSubmits(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	revision := f.revision()
	f.answers["GET /v1/gate"] = `{"proposals":[` + f.gateEntry(proposalID, "pending", "intact") + `]}`

	stdout, stderr, code := f.run("approvals", "propose", f.bundle, "--pr", "12", "--blocks", "HEP-482, HEP-7",
		"--json")
	if code != 0 {
		t.Fatalf("propose exit %d: %s", code, stderr)
	}

	got := decodeJSON(t, stdout)
	want := map[string]any{
		"proposal_id": proposalID, "revision": revision, "verdict": "pending",
		"console_url": consoleURL + "/proposals/" + proposalID + "/revisions/" + revision,
	}

	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v; want %v", key, got[key], value)
		}
	}

	media := map[string]string{}

	var submissions []apiCall

	for _, call := range f.received() {
		if call.auth != "Bearer "+approvalsKey {
			t.Errorf("%s %s sent %q", call.method, call.path, call.auth)
		}

		switch {
		case strings.HasPrefix(call.path, "/v1/blobs/"):
			media[strings.TrimPrefix(call.path, "/v1/blobs/")] = call.media
		case call.path == "/v1/proposals/"+proposalID+"/revisions/"+revision && call.method == http.MethodPut:
			submissions = append(submissions, call)
		case call.path == "/v1/gate" && call.query == "pr=12&repository=github.com%2Facme%2Fsite":
		default:
			t.Errorf("unexpected call %s %s", call.method, call.path)
		}
	}

	wantMedia := map[string]string{
		sum(fixtureArtifacts["capture"]): "image/png",
		sum(fixtureArtifacts["mockup"]):  "text/html",
		sum(fixtureArtifacts["diff"]):    "text/x-diff",
	}
	if len(media) != len(wantMedia) {
		t.Errorf("uploaded %v; want %v", media, wantMedia)
	}

	for hash, kind := range wantMedia {
		if media[hash] != kind {
			t.Errorf("artifact %s uploaded as %q; want %q", hash, media[hash], kind)
		}
	}

	if len(submissions) != 2 {
		t.Fatalf("submitted %d times; want 2 (missing artifacts, then stored)", len(submissions))
	}

	var body struct {
		PR       *hepa.PullRequest `json:"pr"`
		Blocks   []string          `json:"blocks"`
		Manifest struct {
			ProposalID string `json:"proposal_id"`
		} `json:"manifest"`
	}

	decodeInto(t, string(submissions[1].body), &body)

	if body.PR == nil || *body.PR != (hepa.PullRequest{Repository: "github.com/acme/site", Number: 12}) {
		t.Errorf("pr = %+v", body.PR)
	}

	if len(body.Blocks) != 2 || body.Blocks[0] != "HEP-482" || body.Blocks[1] != "HEP-7" {
		t.Errorf("blocks = %v", body.Blocks)
	}

	if body.Manifest.ProposalID != proposalID {
		t.Errorf("manifest proposal_id = %q", body.Manifest.ProposalID)
	}
}

// A stored revision submitted again with --pr is answered without a link;
// propose says so instead of reporting a link the pull request lacks.
func TestApprovalsProposeConfirmsThePullRequestLink(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["PUT /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = `{"proposal_id":"` + proposalID +
		`","revision":"` + f.revision() + `","verdict":"pending","version":1}`
	f.answers["GET /v1/gate"] = `{"proposals":[]}`

	_, stderr, code := f.run("approvals", "propose", f.bundle, "--pr", "12")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "did not link") {
		t.Errorf("unlinked repeat: exit %d, %s; want %d", code, stderr, exit.Conflict)
	}
}

func decodeInto(t *testing.T, text string, value any) {
	t.Helper()

	if err := sonic.UnmarshalString(text, value); err != nil {
		t.Fatalf("not the JSON expected: %v\n%s", err, text)
	}
}

func TestApprovalsProposePolicyBindsANewRevision(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	before := f.revision()

	f.cwd = f.bundle

	stdout, stderr, code := f.run("approvals", "propose", "--policy", policyID, "--json")
	if code != 0 {
		t.Fatalf("propose exit %d: %s", code, stderr)
	}

	after := f.revision()
	if after == before {
		t.Fatal("binding a policy kept the revision")
	}

	if got := decodeJSON(t, stdout)["revision"]; got != after {
		t.Errorf("revision = %v; want the rewritten bundle's %s", got, after)
	}

	raw, err := os.ReadFile(filepath.Join(f.bundle, "manifest.json"))
	if err != nil || !strings.Contains(string(raw), policyID) {
		t.Fatalf("manifest.json does not name the policy: %v\n%s", err, raw)
	}

	if _, stderr, code = f.run("approvals", "propose", "--policy", "6f0e8d2c-1b3a-4c7d-9e6f-a1b2c3d4e5f6"); code !=
		int(exit.Usage) || !strings.Contains(stderr, "already names policy") {
		t.Errorf("a second policy: exit %d, %s", code, stderr)
	}
}

func TestApprovalsProposeRefusesABadBundle(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.cwd = f.home

	if _, stderr, code := f.run("approvals", "propose"); code != int(exit.Usage) ||
		!strings.Contains(stderr, "manifest.json") {
		t.Errorf("no bundle: exit %d, %s", code, stderr)
	}

	f.write(filepath.Join(f.bundle, "artifacts", "sha256", sum(fixtureArtifacts["capture"])), "tampered")

	_, stderr, code := f.run("approvals", "propose", f.bundle)
	if code != int(exit.Usage) || !strings.Contains(stderr, "does not hash to its address") {
		t.Errorf("tampered artifact: exit %d, %s", code, stderr)
	}
}

func TestApprovalsProposeRefusesIncompleteOlderBundles(t *testing.T) {
	t.Parallel()

	for _, field := range []string{"summary", "harness"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			m := f.manifest("")
			delete(m, field)

			raw, err := sonic.ConfigStd.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(f.bundle, manifest.BundleManifest)
			f.write(path, string(raw))

			_, stderr, code := f.run("approvals", "propose", f.bundle, "--policy", workspaceID)
			if code != int(exit.Usage) || !strings.Contains(stderr, field) {
				t.Errorf("missing %s: exit %d, %s", field, code, stderr)
			}

			if calls := f.received(); len(calls) != 0 {
				t.Errorf("propose contacted the API: %v", calls)
			}

			root, err := os.OpenRoot(f.bundle)
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			})

			if got, err := root.ReadFile(manifest.BundleManifest); err != nil || string(got) != string(raw) {
				t.Errorf("propose rewrote the bundle: %s, %v", got, err)
			}
		})
	}
}

func TestApprovalsProposeRetriesStoredHistoricalBundle(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	m := f.manifest("")
	delete(m, "harness")

	raw, err := sonic.ConfigStd.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	_, revision, err := manifest.Canonical(raw)
	if err != nil {
		t.Fatal(err)
	}

	f.write(filepath.Join(f.bundle, manifest.BundleManifest), string(raw))

	const route = "/v1/proposals/" + proposalID + "/revisions/"

	f.answers[http.MethodPut+" "+route+revision] = `{"proposal_id":"` + proposalID +
		`","revision":"` + revision + `","verdict":"approved","version":1}`

	out, stderr, code := f.run("approvals", "propose", f.bundle)
	if code != 0 || !strings.Contains(out, revision) || !strings.Contains(out, "0 artifacts uploaded") {
		t.Fatalf("stored revision: exit %d, %s %s", code, out, stderr)
	}
}

func TestApprovalsKey(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, key, want string
	}{
		{"unset", "", "hep login --env qa"},
		{"not a hep key", "sk-something", "hep_"},
		{"retired", "hep-v1-revokedkey0123456789", "hep_"},
		{"refused", "hep_" + strings.Repeat("r", 88), "401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			f.key = tc.key

			_, stderr, code := f.run("approvals", "status", proposalID)
			if code != int(exit.Auth) || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d, %s; want %d naming %q", code, stderr, exit.Auth, tc.want)
			}

			if tc.key != "" && strings.Contains(stderr, tc.key) {
				t.Errorf("the key was printed: %s", stderr)
			}
		})
	}
}

func TestApprovalsStatus(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["GET /v1/proposals/"+proposalID] = `{"id":"` + proposalID + `","title":"Checkout redesign",` +
		`"state":"open","current_revision":"` + f.revision() + `","verdict":"pending",` +
		`"tally":{"verdict":"pending","approvals":1,"decisions":[]},"revisions":[],"blocks":["HEP-482"],"version":3}`
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = f.revisionView("pending",
		"Looks close")

	stdout, stderr, code := f.run("approvals", "status", proposalID, "--json")
	if code != 0 {
		t.Fatalf("status exit %d: %s", code, stderr)
	}

	var status struct {
		Verdict         string `json:"verdict"`
		CurrentRevision string `json:"current_revision"`
		Revision        struct {
			Commit    string          `json:"commit"`
			Decisions []hepa.Decision `json:"decisions"`
		} `json:"revision"`
	}

	decodeInto(t, stdout, &status)

	if status.Verdict != "pending" || status.CurrentRevision != f.revision() || status.Revision.Commit != f.commit ||
		len(status.Revision.Decisions) != 1 {
		t.Errorf("status = %+v; want the proposal with its current revision", status)
	}

	stdout, _, code = f.run("approvals", "status", proposalID)
	if code != 0 || !strings.Contains(stdout, "Checkout redesign") || !strings.Contains(stdout, f.commit) ||
		!strings.Contains(stdout, "Looks close") {
		t.Errorf("text status: exit %d\n%s", code, stdout)
	}

	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = f.revisionView("approved", "")

	stdout, _, code = f.run("approvals", "status", proposalID, "--revision", f.revision(), "--json")
	if got := decodeJSON(t, stdout); code != 0 || got["commit"] != f.commit || got["verdict"] != "approved" {
		t.Errorf("revision status: exit %d, %v", code, got)
	}

	if _, _, code = f.run("approvals", "status", "missing-proposal"); code != int(exit.NotFound) {
		t.Errorf("unknown proposal: exit %d; want %d", code, exit.NotFound)
	}

	if _, stderr, code = f.run("approvals", "status", "Not/An/ID"); code != int(exit.Usage) ||
		strings.Contains(stderr, "Not/An/ID") {
		t.Errorf("invalid id: exit %d, %s", code, stderr)
	}
}

// revisionView is GET /v1/proposals/{id}/revisions/{revision} of the
// fixture's revision with verdict and one decision comment.
func (f *approvalsFixture) revisionView(verdict, comment string) string {
	decisions := "[]"
	if comment != "" {
		decisions = `[{"at":"2026-11-25T12:00:00Z","decision":"` + verdict + `","decider_name":"Ana",` +
			`"comment":"` + comment + `"}]`
	}

	return `{"proposal_id":"` + proposalID + `","revision":"` + f.revision() + `","verdict":"` + verdict +
		`","evidence_state":"intact","repository":"github.com/acme/site","commit":"` + f.commit +
		`","covered":[{"path":"web","tree":"` + f.tree + `"}],"policy":{"id":"` + policyID +
		`","kind":"any","version":1,"required":1},"tally":{"verdict":"` + verdict +
		`","approvals":1,"decisions":[]},"decisions":` + decisions + `,"current":true,` +
		`"submitted_at":"2026-11-25T11:00:00Z","submitter":{"kind":"key","id":"k1"},"evidence_digest":"x"}`
}

func TestApprovalsWaitExitCodes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		waits   []string
		verdict string
		comment string
		stale   bool
		lost    bool
		// gone: the revision view says it is no longer current.
		gone bool
		code exit.Code
		// gate replaces the gate's verdict and evidence ("" keeps approved,
		// intact): a change between the revision read and the gate read.
		gate, gateEvidence string
		// gateOther: the gate answers another, current revision; later is
		// the watched revision's view on reads after the first.
		gateOther bool
		later     string
		want      string
	}{
		{
			name: "approved", waits: []string{`{"verdict":"approved"}`}, verdict: "approved", code: exit.OK,
			want: "approved",
		},
		{
			name: "approved after timeouts", verdict: "approved", code: exit.OK, want: "approved",
			waits: []string{`{"verdict":"pending","timed_out":true}`, `{"verdict":"approved"}`},
		},
		{
			name: "approved but stale", waits: []string{`{"verdict":"approved"}`}, verdict: "approved", stale: true,
			code: exit.StaleCapture, want: "web",
		},
		{
			name: "approved but evidence lost", waits: []string{`{"verdict":"approved"}`}, verdict: "approved",
			lost: true, code: exit.Rejected, want: "evidence is deleted",
		},
		{
			name: "approved poll, superseded by the time it is read", waits: []string{`{"verdict":"approved"}`},
			verdict: "approved", gone: true, code: exit.Rejected, want: "superseded",
		},
		{
			name: "approved poll, pending again by the time it is read", waits: []string{`{"verdict":"approved"}`},
			verdict: "pending", code: exit.Waiting, want: "pending",
		},
		{
			name: "changes requested", waits: []string{`{"verdict":"changes_requested"}`},
			verdict: "changes_requested", comment: "Make the button larger", code: exit.Rejected,
			want: "Make the button larger",
		},
		{
			name: "superseded", waits: []string{`{"verdict":"pending","superseded":true}`}, verdict: "pending",
			code: exit.Rejected, want: "superseded",
		},
		{
			name: "timeout", waits: []string{`{"verdict":"pending","timed_out":true}`}, verdict: "pending",
			code: exit.Waiting, want: consoleURL,
		},
		{
			name: "approved view, withdrawn by the gate read", waits: []string{`{"verdict":"approved"}`},
			verdict: "approved", gate: "withdrawn", gateEvidence: "intact", code: exit.Rejected, want: "withdrawn",
		},
		{
			name: "approved view, evidence lost by the gate read", waits: []string{`{"verdict":"approved"}`},
			verdict: "approved", gate: "approved", gateEvidence: "deleted", code: exit.Rejected,
			want: "evidence is deleted",
		},
		{
			name: "approved view, pending again by the gate read", waits: []string{`{"verdict":"approved"}`},
			verdict: "approved", gate: "pending", gateEvidence: "intact", code: exit.Waiting, want: "pending",
		},
		{
			name: "approved view, gate on another revision", waits: []string{`{"verdict":"approved"}`},
			verdict: "approved", gate: "changes_requested", gateEvidence: "intact", gateOther: true,
			code: exit.Rejected, want: "superseded",
		},
		{
			name: "approved view, changes requested by the gate read", waits: []string{`{"verdict":"approved"}`},
			verdict: "approved", gate: "changes_requested", gateEvidence: "intact", later: "changes_requested",
			code: exit.Rejected, want: "Make the button larger",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			revision := f.revision()

			for i, answer := range tc.waits {
				tc.waits[i] = strings.Replace(answer, "{", `{"revision":"`+revision+`",`, 1)
			}

			f.waits = tc.waits

			view := f.revisionView(tc.verdict, tc.comment)
			if tc.lost {
				view = strings.Replace(view, `"evidence_state":"intact"`, `"evidence_state":"deleted"`, 1)
			}

			if tc.gone {
				view = strings.Replace(view, `"current":true`, `"current":false`, 1)
			}

			f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+revision] = view

			if tc.later != "" {
				f.laterView = f.revisionView(tc.later, "Make the button larger")
			}

			if tc.gate != "" {
				entry := f.gateEntry(proposalID, tc.gate, tc.gateEvidence)
				if tc.gateOther {
					entry = strings.Replace(entry, revision, strings.Repeat("b", 64), 1)
				}

				f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` + entry + `]}`
			}

			if tc.stale {
				f.change()
			}

			stdout, stderr, code := f.run("approvals", "wait", proposalID, "--revision", revision, "--timeout", "2m")
			if code != int(tc.code) || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit %d; want %d naming %q\n%s\n%s", code, tc.code, tc.want, stdout, stderr)
			}

			if tc.gateOther {
				stdout, _, _ = f.run("approvals", "wait", proposalID, "--revision", revision, "--json")
				if got := decodeJSON(t, stdout); got["verdict"] == tc.gate {
					t.Errorf("report %v carries the other revision's verdict", got)
				}
			}

			for _, call := range f.received() {
				if strings.HasSuffix(call.path, "/wait") && call.query != "timeout=60" {
					t.Errorf("long poll %s; want timeout=60", call.query)
				}
			}
		})
	}
}

func TestApprovalsWaitNeedsARevision(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)

	if _, _, code := f.run("approvals", "wait", proposalID); code != int(exit.Usage) {
		t.Errorf("no --revision: exit %d", code)
	}

	if _, _, code := f.run("approvals", "wait", proposalID, "--revision", "abc"); code != int(exit.Usage) {
		t.Errorf("bad --revision: exit %d", code)
	}
}

// gateEntry is one entry of a gate answer for the fixture's revision, under
// a rule that requires the captured path "web".
func (f *approvalsFixture) gateEntry(id, verdict, evidence string) string {
	return `{"proposal_id":"` + id + `","state":"open","revision":"` + f.revision() + `","verdict":"` + verdict +
		`","evidence_digest":"x","evidence_state":"` + evidence + `","repository":"github.com/acme/site",` +
		`"commit":"` + f.commit + `","covered":[{"path":"web","tree":"` + f.tree + `"}],` +
		`"tally":{"verdict":"` + verdict + `","approvals":1,"decisions":[]},` +
		`"policy":{"id":"` + policyID + `","kind":"any","version":1,"required":1},"attestations":[],` +
		`"required":["web"],"missing":[]}`
}

func TestApprovalsRequireTheRulesCoverage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, from, to, want string
	}{
		{
			name: "a rule path the capture misses", from: `"required":["web"],"missing":[]`,
			to: `"required":["web","styles"],"missing":["styles"]`, want: approvals.ReasonNotCaptured,
		},
		{
			name: "an api that does not say", from: `,"required":["web"],"missing":[]`, to: ``,
			want: approvals.ReasonCoverageUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			entry := strings.Replace(f.gateEntry(proposalID, "approved", "intact"), tc.from, tc.to, 1)
			f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` + entry + `]}`

			stdout, stderr, code := f.run("approvals", "check", proposalID)
			if code != int(exit.StaleCapture) || !strings.Contains(stdout, tc.want) {
				t.Errorf("check: exit %d; want %d naming %q\n%s\n%s", code, exit.StaleCapture, tc.want, stdout, stderr)
			}

			revision := f.revision()
			f.waits = []string{`{"revision":"` + revision + `","verdict":"approved"}`}
			f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+revision] = f.revisionView("approved", "")

			stdout, stderr, code = f.run("approvals", "wait", proposalID, "--revision", revision)
			if code != int(exit.StaleCapture) || !strings.Contains(stdout, tc.want) {
				t.Errorf("wait: exit %d; want %d naming %q\n%s\n%s", code, exit.StaleCapture, tc.want, stdout, stderr)
			}
		})
	}
}

func TestApprovalsCheckExitCodes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		verdict  string
		evidence string
		stale    bool
		revision string
		code     exit.Code
		want     string
	}{
		{name: "approved", verdict: "approved", evidence: "intact", code: exit.OK, want: "approved"},
		{
			name: "stale capture", verdict: "approved", evidence: "intact", stale: true, code: exit.StaleCapture,
			want: "web",
		},
		{name: "pending", verdict: "pending", evidence: "intact", code: exit.Waiting, want: consoleURL},
		{name: "changes requested", verdict: "changes_requested", evidence: "intact", code: exit.Rejected},
		{name: "evidence lost", verdict: "approved", evidence: "deleted", code: exit.Rejected, want: "evidence"},
		{
			name: "older revision", verdict: "approved", evidence: "intact", code: exit.Rejected,
			revision: strings.Repeat("ab", 32), want: "superseded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` +
				f.gateEntry(proposalID, tc.verdict, tc.evidence) + `]}`

			if tc.stale {
				f.change()
			}

			args := []string{"approvals", "check", proposalID}
			if tc.revision != "" {
				args = append(args, "--revision", tc.revision)
			}

			stdout, stderr, code := f.run(args...)
			if code != int(tc.code) || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit %d; want %d naming %q\n%s\n%s", code, tc.code, tc.want, stdout, stderr)
			}

			stdout, _, _ = f.run(append(args, "--json")...)

			var report struct {
				Proposals []struct {
					Stale []approvals.StalePath `json:"stale"`
				} `json:"proposals"`
			}

			decodeInto(t, stdout, &report)

			if len(report.Proposals) != 1 {
				t.Fatalf("--json proposals = %v", report.Proposals)
			}

			if stale := report.Proposals[0].Stale; tc.stale != (len(stale) == 1) {
				t.Errorf("stale = %v", stale)
			}
		})
	}
}

func TestApprovalsCheckPullRequest(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["GET /v1/gate"] = `{"proposals":[` + f.gateEntry(proposalID, "approved", "intact") + `,` +
		f.gateEntry("checkout-copy", "pending", "intact") + `]}`

	stdout, stderr, code := f.run("approvals", "check", "--pr", "12")
	if code != int(exit.Waiting) || !strings.Contains(stdout, "checkout-copy") {
		t.Errorf("one pending of two: exit %d\n%s\n%s", code, stdout, stderr)
	}

	for _, call := range f.received() {
		if call.path == "/v1/gate" && call.query != "pr=12&repository=github.com%2Facme%2Fsite" {
			t.Errorf("gate query %q", call.query)
		}
	}

	f.answers["GET /v1/gate"] = `{"proposals":[]}`

	if _, _, code = f.run("approvals", "check", "--pr", "12"); code != int(exit.NotFound) {
		t.Errorf("no linked proposal: exit %d; want %d", code, exit.NotFound)
	}

	if _, _, code = f.run("approvals", "check", proposalID, "--pr", "12"); code != int(exit.Usage) {
		t.Errorf("both an id and --pr: exit %d", code)
	}

	if _, _, code = f.run("approvals", "check"); code != int(exit.Usage) {
		t.Errorf("neither an id nor --pr: exit %d", code)
	}
}

func TestApprovalsCheckOutsideARepository(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` +
		f.gateEntry(proposalID, "approved", "intact") + `]}`
	f.cwd = f.bundle

	if _, stderr, code := f.run("approvals", "check", proposalID); code != int(exit.Blocked) {
		t.Errorf("outside a repository: exit %d, %s", code, stderr)
	}
}

func TestApprovalsWithdraw(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["POST /v1/proposals/"+proposalID+"/withdraw"] = `{"proposal_id":"` + proposalID +
		`","revision":"` + f.revision() + `","verdict":"withdrawn","version":4}`

	stdout, stderr, code := f.run("approvals", "withdraw", proposalID, "--json")
	if code != 0 || decodeJSON(t, stdout)["verdict"] != "withdrawn" {
		t.Errorf("withdraw exit %d: %s %s", code, stdout, stderr)
	}

	f.answers["POST /v1/proposals/"+proposalID+"/withdraw"] = `{"code":"stale_version","detail":"changed"}`
	f.status["POST /v1/proposals/"+proposalID+"/withdraw"] = http.StatusConflict

	if _, _, code = f.run("approvals", "withdraw", proposalID); code != int(exit.Conflict) {
		t.Errorf("409: exit %d; want %d", code, exit.Conflict)
	}
}

func TestApprovalsCheckStaleReasons(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(f *approvalsFixture) string
		want   string
	}{
		{
			name: "covered path removed",
			change: func(f *approvalsFixture) string {
				f.git("rm", "-q", "-r", "web")
				f.git("commit", "-q", "-m", "remove")

				return f.gateEntry(proposalID, "approved", "intact")
			},
			want: approvals.ReasonMissing,
		},
		{
			name: "capture commit not fetched",
			change: func(f *approvalsFixture) string {
				return strings.ReplaceAll(f.gateEntry(proposalID, "approved", "intact"), f.commit,
					strings.Repeat("e", 40))
			},
			want: approvals.ReasonNoCapture,
		},
		{
			name: "recorded tree is not the capture's",
			change: func(f *approvalsFixture) string {
				return strings.ReplaceAll(f.gateEntry(proposalID, "approved", "intact"), f.tree,
					strings.Repeat("d", 40))
			},
			want: approvals.ReasonRecorded,
		},
		{
			name: "change outside the covered paths",
			change: func(f *approvalsFixture) string {
				f.write(filepath.Join(f.repo, "README"), "changed\n")
				f.git("commit", "-q", "-am", "readme")

				return f.gateEntry(proposalID, "approved", "intact")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` + tc.change(f) + `]}`

			stdout, stderr, code := f.run("approvals", "check", proposalID)

			want := exit.StaleCapture
			if tc.want == "" {
				want = exit.OK
			}

			if code != int(want) || !strings.Contains(stdout, tc.want) {
				t.Errorf("exit %d; want %d naming %q\n%s\n%s", code, want, tc.want, stdout, stderr)
			}
		})
	}
}

func TestApprovalsNeverApproveUnboundContent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		entry func(f *approvalsFixture) string
		code  exit.Code
		want  string
	}{
		{
			name: "nothing covered",
			entry: func(f *approvalsFixture) string {
				return strings.Replace(f.gateEntry(proposalID, "approved", "intact"),
					`[{"path":"web","tree":"`+f.tree+`"}]`, `[]`, 1)
			},
			code: exit.StaleCapture, want: approvals.ReasonNothingCovered,
		},
		{
			name: "another repository",
			entry: func(f *approvalsFixture) string {
				return strings.Replace(f.gateEntry(proposalID, "approved", "intact"), "github.com/acme/site",
					"github.com/acme/other", 1)
			},
			code: exit.Blocked, want: "github.com/acme/other",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` + tc.entry(f) + `]}`

			stdout, stderr, code := f.run("approvals", "check", proposalID)
			if code != int(tc.code) || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("check: exit %d; want %d naming %q\n%s\n%s", code, tc.code, tc.want, stdout, stderr)
			}
		})
	}

	f := newApprovalsFixture(t)
	revision := f.revision()
	f.waits = []string{`{"revision":"` + revision + `","verdict":"approved"}`}
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+revision] = f.revisionView("approved", "")
	// The gate snapshot that decides the approval names another repository.
	f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` + strings.Replace(
		f.gateEntry(proposalID, "approved", "intact"), "github.com/acme/site", "github.com/acme/other", 1) + `]}`

	if _, stderr, code := f.run("approvals", "wait", proposalID, "--revision", revision); code != int(exit.Blocked) {
		t.Errorf("wait in another repository: exit %d, %s", code, stderr)
	}
}

func TestApprovalsWaitTimeoutBoundsTheOutstandingPoll(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.hang.Store(true)

	start := time.Now()

	_, stderr, code := f.run("approvals", "wait", proposalID, "--revision", f.revision(), "--timeout", "200ms")
	if code != int(exit.Waiting) {
		t.Errorf("a poll past --timeout: exit %d, %s; want %d", code, stderr, exit.Waiting)
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("waited %v past a 200ms --timeout", elapsed)
	}
}

func TestApprovalsCheckPullRequestFromAFork(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.git("remote", "set-url", "origin", "https://github.com/someone/site.git")
	f.answers["GET /v1/gate"] = `{"proposals":[` + f.gateEntry(proposalID, "approved", "intact") + `]}`

	if _, stderr, code := f.run("approvals", "check", "--pr", "12", "--repository",
		"github.com/acme/site"); code != 0 {
		t.Errorf("fork checkout of the upstream pull request: exit %d, %s", code, stderr)
	}

	f.answers["GET /v1/gate"] = `{"proposals":[` + strings.Replace(f.gateEntry(proposalID, "approved", "intact"),
		"github.com/acme/site", "github.com/acme/other", 1) + `]}`

	if _, stderr, code := f.run("approvals", "check", "--pr", "12", "--repository",
		"github.com/acme/site"); code != int(exit.Blocked) {
		t.Errorf("a linked capture of another repository: exit %d, %s", code, stderr)
	}
}

// A terminal poll answered at once, then a revision read that stalls: the
// read is bounded by the same --timeout and the outcome is still waiting.
func TestApprovalsWaitTimeoutBoundsTheDecisiveReads(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.waits = []string{`{"verdict":"approved"}`}
	f.hangRevision.Store(true)

	type result struct {
		stdout, stderr string
		code           int
	}

	done := make(chan result, 1)

	go func() {
		stdout, stderr, code := f.run("approvals", "wait", proposalID, "--revision", f.revision(),
			"--timeout", "200ms", "--json")
		done <- result{stdout, stderr, code}
	}()

	select {
	case got := <-done:
		if got.code != int(exit.Waiting) {
			t.Errorf("a stalled decisive read: exit %d, %s; want %d", got.code, got.stderr, exit.Waiting)
		}

		if report := decodeJSON(t, got.stdout); report["verdict"] != "pending" || report["timed_out"] != true {
			t.Errorf("report = %v; want pending and timed out", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled revision read outlived a 200ms --timeout")
	}
}

// A revision view that is no longer current (a revision submitted between
// status's two reads) is never presented as the current one.
func TestApprovalsStatusRefusesARevisionNoLongerCurrent(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["GET /v1/proposals/"+proposalID] = `{"id":"` + proposalID + `","title":"Checkout redesign",` +
		`"state":"open","current_revision":"` + f.revision() + `","verdict":"pending",` +
		`"tally":{"verdict":"pending","approvals":1,"decisions":[]},"revisions":[{"revision":"` + f.revision() +
		`","verdict":"pending","evidence_state":"intact"}],"blocks":[],"version":3}`
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = strings.Replace(
		f.revisionView("approved", ""), `"current":true`, `"current":false`, 1)

	stdout, stderr, code := f.run("approvals", "status", proposalID, "--json")
	if code == 0 || strings.Contains(stdout, `"approved"`) || !strings.Contains(stderr, "changed") {
		t.Errorf("status over a superseded revision: exit %d\n%s\n%s", code, stdout, stderr)
	}

	// The same revision decided between the two reads: one verdict shows.
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = f.revisionView("approved", "")

	stdout, stderr, code = f.run("approvals", "status", proposalID, "--json")

	var status struct {
		Verdict string `json:"verdict"`
		Tally   struct {
			Verdict string `json:"verdict"`
		} `json:"tally"`
		Revisions []struct {
			Verdict string `json:"verdict"`
		} `json:"revisions"`
	}

	decodeInto(t, stdout, &status)

	if code != 0 || status.Verdict != "approved" || status.Tally.Verdict != "approved" ||
		len(status.Revisions) != 1 || status.Revisions[0].Verdict != "approved" {
		t.Errorf("status decided between its reads: exit %d, %+v, %s; want approved throughout", code, status, stderr)
	}
}

// A change request the gate establishes stays a rejection when the read of
// its comments stalls past --timeout.
func TestApprovalsWaitKeepsARejectionWhoseCommentsStall(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.waits = []string{`{"revision":"` + f.revision() + `","verdict":"approved"}`}
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = f.revisionView("approved", "")
	f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` +
		f.gateEntry(proposalID, "changes_requested", "intact") + `]}`
	f.laterView, f.hangLater = f.revisionView("changes_requested", "Larger"), true

	// The budget covers the poll and the gate read under -race; the comments
	// read stalls through all that is left of it.
	_, stderr, code := f.run("approvals", "wait", proposalID, "--revision", f.revision(), "--timeout", "3s")
	if code != int(exit.Rejected) {
		t.Errorf("a change request whose comments stall: exit %d, %s; want %d", code, stderr, exit.Rejected)
	}
}

// --project labels the proposal: absent keeps the label, empty clears it,
// and a label the api refuses is a usage error before any request.
func TestApprovalsProposeLabelsTheProject(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		args []string
		want string
		sent bool
	}{
		"a label":  {args: []string{"--project", "Checkout"}, want: "Checkout", sent: true},
		"cleared":  {args: []string{"--project", ""}, want: "", sent: true},
		"absent":   {},
		"64 runes": {args: []string{"--project", strings.Repeat("é", 64)}, want: strings.Repeat("é", 64), sent: true},
		"64 decomposed": {
			args: []string{"--project", strings.Repeat("e\u0301", 64)}, want: strings.Repeat("é", 64), sent: true,
		},
		"white space": {args: []string{"--project", " \tCheck \n\t out  "}, want: "Check out", sent: true},
	} {
		f := newApprovalsFixture(t)
		f.answers["GET /v1/gate"] = `{"proposals":[` + f.gateEntry(proposalID, "pending", "intact") + `]}`

		if _, stderr, code := f.run(append([]string{"approvals", "propose", f.bundle}, test.args...)...); code != 0 {
			t.Fatalf("%s: propose exit %d: %s", name, code, stderr)
		}

		for _, call := range f.received() {
			if call.method != http.MethodPut || !strings.Contains(call.path, "/revisions/") {
				continue
			}

			var body map[string]any

			decodeInto(t, string(call.body), &body)

			if project, sent := body["project"]; sent != test.sent || (sent && project != test.want) {
				t.Errorf("%s: project %v (sent %v); want %q (sent %v)", name, project, sent, test.want, test.sent)
			}
		}
	}

	for name, project := range map[string]string{
		"65 characters": strings.Repeat("a", 65), "a control": "a\x07b", "a zero-width space": "a\u200bb",
		"a bidi override": "a\u202eb", "invalid UTF-8": "a\xffb",
	} {
		f := newApprovalsFixture(t)

		before, err := os.ReadFile(filepath.Join(f.bundle, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}

		_, stderr, code := f.run("approvals", "propose", f.bundle, "--project", project, "--policy",
			"6f0e8d2c-1b3a-4c7d-9e6f-a1b2c3d4e5f6")
		if code != int(exit.Usage) || len(f.received()) != 0 {
			t.Errorf("%s: exit %d, %s, %d requests; want a usage error before any request", name, code, stderr,
				len(f.received()))
		}

		after, err := os.ReadFile(filepath.Join(f.bundle, "manifest.json"))
		if err != nil || !bytes.Equal(after, before) {
			t.Errorf("%s: the refused propose changed manifest.json (%v)", name, err)
		}
	}
}
