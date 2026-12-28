// Package approvals provides a client for the hepos Approvals API.
package approvals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"
)

const (
	// requestTimeout bounds an ordinary API call.
	requestTimeout = 30 * time.Second
	// uploadTimeout bounds one artifact upload (at most 20 MiB).
	uploadTimeout = 5 * time.Minute
	// MaxWait is the longest supported poll duration in seconds.
	MaxWait = 60
	// maxAnswer limits the response size. The largest is a person's note
	// with its screenshots: 6 MiB of images in base64.
	maxAnswer = 9 << 20
	// MaxAnswerProposals is the most proposals one read of answers names.
	MaxAnswerProposals = 50
	// maxDetail bounds the problem detail in an error message.
	maxDetail = 512
)

// Revision verdicts.
const (
	Pending          = "pending"
	Approved         = "approved"
	ChangesRequested = "changes_requested"
	Superseded       = "superseded"
	Withdrawn        = "withdrawn"
	Invalidated      = "invalidated"
)

// ImplementationRequired is a gate verdict, not a revision verdict. The
// reviewer approved a design, not its implementation.
const ImplementationRequired = "implementation_required"

// Intact is the evidence state of a revision whose artifacts are all held.
const Intact = "intact"

type (
	// PullRequest names a GitHub pull request: github.com/<owner>/<repo>
	// and its number.
	PullRequest struct {
		Repository string `json:"repository"`
		Number     int    `json:"number"`
	}

	// Tally is a revision's verdict under its bound policy and the
	// decisions that count.
	Tally struct {
		Verdict         string         `json:"verdict"`
		Approvals       int            `json:"approvals"`
		Decisions       []string       `json:"decisions"`
		OptionVotes     map[string]int `json:"option_votes,omitempty"`
		WinningOptionID string         `json:"winning_option_id,omitempty"`
	}

	// Submitter names who submitted a revision.
	Submitter struct {
		Kind      string `json:"kind"`
		ID        string `json:"id"`
		OwnerName string `json:"owner_name,omitempty"`
	}

	// RevisionSummary is one revision of a proposal's history.
	RevisionSummary struct {
		PreviouslyApprovedOptionID string            `json:"previously_approved_option_id,omitempty"`
		SubmittedAt                time.Time         `json:"submitted_at"`
		Submitter                  Submitter         `json:"submitter"`
		Revision                   string            `json:"revision"`
		EvidenceDigest             string            `json:"evidence_digest"`
		Verdict                    string            `json:"verdict"`
		EvidenceState              string            `json:"evidence_state"`
		CarriedFrom                string            `json:"carried_from,omitempty"`
		Options                    []manifest.Option `json:"options,omitempty"`
		Screens                    []manifest.Screen `json:"screens,omitempty"`
		WinningOptionID            string            `json:"winning_option_id,omitempty"`
	}

	// Hept is what hepos Todo last answered about the proposal's item.
	Hept struct {
		Item          string   `json:"item,omitempty"`
		Outcome       string   `json:"outcome"`
		UnknownBlocks []string `json:"unknown_blocks"`
		RefusedBlocks []string `json:"refused_blocks"`
		Error         string   `json:"error,omitempty"`
	}

	// Proposal is GET /v1/proposals/{id}.
	Proposal struct {
		UpdatedAt       time.Time         `json:"updated_at"`
		Hept            *Hept             `json:"hept"`
		ID              string            `json:"id"`
		Type            string            `json:"type"`
		Title           string            `json:"title"`
		State           string            `json:"state"`
		CurrentRevision string            `json:"current_revision"`
		WinningOptionID string            `json:"winning_option_id,omitempty"`
		Verdict         string            `json:"verdict"`
		Tally           Tally             `json:"tally"`
		Revisions       []RevisionSummary `json:"revisions"`
		PullRequests    []PullRequest     `json:"pull_requests"`
		Blocks          []string          `json:"blocks"`
		Metadata        map[string]string `json:"metadata,omitempty"`
		Webhook         *Webhook          `json:"webhook,omitempty"`
		Version         int64             `json:"version"`
	}

	// Extras are what a submitter attaches to a proposal beside its
	// evidence. Metadata is merged by key and an empty value removes one; a
	// nil WebhookURL keeps the webhook and an empty one removes it.
	Extras struct {
		Metadata   map[string]string `json:"metadata,omitempty"`
		WebhookURL *string           `json:"webhook_url,omitempty"`
	}

	// Attached is a proposal's metadata and webhook after a change.
	Attached struct {
		ProposalID string            `json:"proposal_id"`
		Metadata   map[string]string `json:"metadata"`
		Webhook    *Webhook          `json:"webhook,omitempty"`
	}

	// Webhook is where a proposal's approval and rejection are sent: only
	// its origin, as the rest may carry a token.
	Webhook struct {
		Origin   string       `json:"origin"`
		LastCall *WebhookCall `json:"last_call,omitempty"`
	}

	// WebhookCall is how the newest call went: State is pending, delivered
	// or failed, and Status the receiver's last HTTP status.
	WebhookCall struct {
		At       time.Time `json:"at"`
		Event    string    `json:"event"`
		Revision string    `json:"revision"`
		State    string    `json:"state"`
		Attempts int       `json:"attempts"`
		Status   int       `json:"status,omitempty"`
	}

	// Waiting is a proposal as the list names it.
	Waiting struct {
		UpdatedAt time.Time `json:"updated_at"`
		ID        string    `json:"id"`
		Title     string    `json:"title"`
		Project   string    `json:"project"`
	}

	// WaitingPage is the first page of the proposals waiting for a person,
	// last changed first, and how many wait in total.
	WaitingPage struct {
		Proposals []Waiting
		Total     int
		// More reports whether Proposals leaves some out.
		More bool
	}

	// Decision is one person's decision on a revision (or the carry-over
	// of earlier approvals).
	Decision struct {
		At       time.Time `json:"at"`
		Decision string    `json:"decision"`
		OptionID string    `json:"option_id,omitempty"`
		// Screens are the outcomes by screen, of a revision with several.
		Screens      []ScreenDecision `json:"screens,omitempty"`
		DeciderName  string           `json:"decider_name,omitempty"`
		Role         string           `json:"role,omitempty"`
		Comment      string           `json:"comment,omitempty"`
		FromRevision string           `json:"from_revision,omitempty"`
	}

	// ScreenDecision is what was decided on one screen; an approval of a
	// screen with designs names one.
	ScreenDecision struct {
		ID       string `json:"id"`
		Decision string `json:"decision"`
		OptionID string `json:"option_id,omitempty"`
	}

	// PolicyRef is the policy version a revision is bound to.
	PolicyRef struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Version  int    `json:"version"`
		Required int    `json:"required"`
	}

	// Revision describes a proposal revision without its manifest or attestations.
	Revision struct {
		RevisionSummary

		ProposalID string             `json:"proposal_id"`
		Repository string             `json:"repository"`
		Commit     string             `json:"commit"`
		Covered    []manifest.Covered `json:"covered"`
		Policy     PolicyRef          `json:"policy"`
		Tally      Tally              `json:"tally"`
		Decisions  []Decision         `json:"decisions"`
		// ApprovedScreens name the design chosen of each screen, once approved.
		ApprovedScreens []ScreenDecision `json:"approved_screens,omitempty"`
		Current         bool             `json:"current"`
	}

	// GateEntry is one proposal as a gate sees it: its current revision.
	GateEntry struct {
		ProposalID     string             `json:"proposal_id"`
		State          string             `json:"state"`
		Revision       string             `json:"revision"`
		Verdict        string             `json:"verdict"`
		EvidenceDigest string             `json:"evidence_digest"`
		EvidenceState  string             `json:"evidence_state"`
		Repository     string             `json:"repository"`
		Commit         string             `json:"commit"`
		Covered        []manifest.Covered `json:"covered"`
		Tally          Tally              `json:"tally"`
		Policy         PolicyRef          `json:"policy"`
		HasOptions     bool               `json:"has_options,omitempty"`
		// Required lists the paths covered by the repository rule. Missing
		// lists those absent from the capture, or is nil if not reported.
		Required []string `json:"required"`
		Missing  []string `json:"missing"`
	}

	// Result is a stored, repeated or withdrawn revision.
	Result struct {
		ProposalID string `json:"proposal_id"`
		Revision   string `json:"revision"`
		Verdict    string `json:"verdict"`
		Version    int64  `json:"version"`
	}

	// WaitAnswer is one long poll's answer.
	WaitAnswer struct {
		Revision        string `json:"revision"`
		Verdict         string `json:"verdict"`
		Superseded      bool   `json:"superseded"`
		TimedOut        bool   `json:"timed_out"`
		WinningOptionID string `json:"winning_option_id,omitempty"`
	}

	// Answer is what a person said on a proposal: a comment, or a decision.
	Answer struct {
		At         time.Time `json:"at"`
		ID         string    `json:"id"`
		ProposalID string    `json:"proposal_id"`
		Title      string    `json:"title"`
		Revision   string    `json:"revision"`
		Kind       string    `json:"kind"`
		Decision   string    `json:"decision,omitempty"`
		OptionID   string    `json:"option_id,omitempty"`
		By         string    `json:"by"`
		Body       string    `json:"body"`
		ImageCount int       `json:"image_count"`
		// NoteCount is how many notes Body numbers, each on a spot of the
		// page: a Reply names one as <ID>:<number>.
		NoteCount int  `json:"note_count,omitempty"`
		Current   bool `json:"current"`
	}

	// AnswerPage lists answers, oldest first. With More, read on since the
	// last one's At. Now is the server's clock.
	AnswerPage struct {
		Now     time.Time `json:"now"`
		Answers []Answer  `json:"answers"`
		More    bool      `json:"more"`
	}

	// FeedbackImage is a screenshot in a person's note.
	FeedbackImage struct {
		MediaType string `json:"media_type"`
		Data      []byte `json:"data"`
	}

	// Submission is the body of a revision's submission.
	Submission struct {
		Extras

		Manifest json.RawMessage `json:"manifest"`
		PR       *PullRequest    `json:"pr,omitempty"`
		Blocks   []string        `json:"blocks,omitempty"`
		// Project names an existing project by name, slug or alias: nil keeps
		// the proposal's explicit project, "" clears it.
		Project *string `json:"project,omitempty"`
	}

	// Project is a workspace project: its canonical slug, display name,
	// alias slugs and the repositories it is the default project of.
	Project struct {
		CreatedAt    time.Time `json:"created_at"`
		UpdatedAt    time.Time `json:"updated_at"`
		Slug         string    `json:"slug"`
		Name         string    `json:"name"`
		Aliases      []string  `json:"aliases"`
		Repositories []string  `json:"repositories"`
	}

	// ProjectRef names a project in a project_unknown refusal.
	ProjectRef struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}

	// NewProject is the body of POST /v1/projects; an empty Slug is derived
	// from Name.
	NewProject struct {
		Name         string   `json:"name"`
		Slug         string   `json:"slug,omitempty"`
		Repositories []string `json:"repositories,omitempty"`
	}

	// ProjectChange is the body of PATCH /v1/projects/{slug}: nil fields are
	// kept; Repositories replaces the set.
	ProjectChange struct {
		Name         *string   `json:"name,omitempty"`
		Slug         *string   `json:"slug,omitempty"`
		Repositories *[]string `json:"repositories,omitempty"`
	}
)

// Problem describes an RFC 9457 error response.
type Problem struct {
	Code    string   `json:"code"`
	Detail  string   `json:"detail"`
	Missing []string `json:"missing"`
	// Projects lists existing projects in a project_unknown refusal.
	Projects []ProjectRef `json:"projects"`
	// Project is the slug of the project a repository_assigned repository
	// belongs to.
	Project string `json:"project"`
	// Field is the input a project_invalid refusal refuses: name, slug or
	// repositories.
	Field  string `json:"field"`
	Status int    `json:"-"`
}

func (p *Problem) Error() string {
	text := "hepos Approvals answered HTTP " + strconv.Itoa(p.Status)
	if code := cleanProblemText(p.Code, 64); code != "" {
		text += " (" + code + ")"
	}

	if detail := cleanProblemText(p.Detail, maxDetail); detail != "" {
		text += ": " + detail
	}

	return text
}

// Problem codes hep reacts to.
const (
	// MissingArtifacts is the code of a submission whose artifacts are not
	// all uploaded yet.
	MissingArtifacts = "missing_artifacts"
	// ProjectUnknown refuses a submission naming no existing project.
	ProjectUnknown = "project_unknown"
	// ProjectNotFound refuses a project path naming no project.
	ProjectNotFound = "project_not_found"
	// ProjectInvalid refuses a name or slug outside the rules.
	ProjectInvalid = "project_invalid"
	// ProjectExists refuses a slug already used by a project.
	ProjectExists = "project_exists"
	// RepositoryAssigned refuses a repository that is another project's default.
	RepositoryAssigned = "repository_assigned"
	// ProjectMergeSelf refuses merging a project into itself.
	ProjectMergeSelf = "project_merge_self"
	// RoleRequired refuses a write by someone who is not an owner or admin.
	RoleRequired = "role_required"
	// RecentSignInRequired refuses a write by a session without a fresh
	// console sign-in, such as a `hep login` session.
	RecentSignInRequired = "recent_sign_in_required"
)

// Client calls one environment's API with a key or a person's access token.
// Construct a Client with New.
type Client struct {
	httpClient http.Client
	origin     string
	bearer     func(context.Context) (string, error)
}

// New constructs an online Approvals client for a trusted API origin. The origin
// must use HTTPS, except for HTTP on localhost or a loopback IP. A nil httpClient
// uses the standard HTTP transport; a supplied client's transport must be trusted.
// New copies the HTTP client without its cookie jar and never follows redirects.
// bearer is called before each request, under that request's deadline.
func New(apiOrigin string, httpClient *http.Client, bearer func(context.Context) (string, error)) (*Client, error) {
	origin, err := url.Parse(apiOrigin)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.Opaque != "" ||
		origin.ForceQuery || origin.RawQuery != "" || strings.Contains(apiOrigin, "#") ||
		(origin.EscapedPath() != "" && origin.EscapedPath() != "/") {
		return nil, errors.New("invalid hepos Approvals API origin")
	}

	if origin.Scheme != "https" && (origin.Scheme != "http" || !isLoopback(origin.Hostname())) {
		return nil, errors.New("hepos Approvals API origin must use HTTPS outside localhost")
	}

	if bearer == nil {
		return nil, errors.New("hepos Approvals credential provider is required")
	}

	c := &Client{origin: strings.TrimSuffix(apiOrigin, "/"), bearer: bearer}
	if httpClient != nil {
		c.httpClient = *httpClient
		c.httpClient.Jar = nil
	}

	c.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return c, nil
}

func isLoopback(host string) bool {
	ip, err := netip.ParseAddr(host)

	return strings.EqualFold(host, "localhost") || (err == nil && ip.IsLoopback())
}

// Submit is PUT /v1/proposals/{id}/revisions/{revision}.
func (c *Client) Submit(ctx context.Context, id, revision string, body Submission) (Result, error) {
	payload, err := sonic.ConfigStd.Marshal(body)
	if err != nil {
		return Result{}, err
	}

	var result Result

	err = c.call(ctx, requestTimeout, http.MethodPut, proposalPath(id)+"/revisions/"+url.PathEscape(revision), nil,
		bytes.NewReader(payload), int64(len(payload)), "application/json", &result)

	return result, err
}

// PutBlob is PUT /v1/blobs/{sha256}: it streams size bytes of body as media.
func (c *Client) PutBlob(ctx context.Context, sha256Hex, media string, size int64, body io.Reader) error {
	if size == 0 {
		body = http.NoBody
	}

	return c.call(ctx, uploadTimeout, http.MethodPut, "/blobs/"+url.PathEscape(sha256Hex), nil, body, size, media,
		nil)
}

// Workspace is GET /v1/workspace: the workspace the credential belongs to.
func (c *Client) Workspace(ctx context.Context) (string, error) {
	var w struct {
		ID string `json:"workspace_id"`
	}

	if err := c.call(ctx, requestTimeout, http.MethodGet, "/workspace", nil, nil, 0, "", &w); err != nil {
		return "", err
	}

	if !manifest.IsUUID(w.ID) {
		return "", errors.New("hepos Approvals named no workspace for this credential")
	}

	return w.ID, nil
}

// Proposal is GET /v1/proposals/{id}.
func (c *Client) Proposal(ctx context.Context, id string) (Proposal, error) {
	var p Proposal

	err := c.call(ctx, requestTimeout, http.MethodGet, proposalPath(id), nil, nil, 0, "", &p)

	return p, err
}

// maxList is the most proposals the API lists on one page.
const maxList = 200

// WaitingForMe is GET /v1/proposals?queue=mine: the proposals the person whose
// credential it is can decide now and has not.
func (c *Client) WaitingForMe(ctx context.Context) (WaitingPage, error) {
	var answer struct {
		Proposals []Waiting `json:"proposals"`
		Counts    struct {
			Mine *int `json:"mine"`
		} `json:"counts"`
		Next string `json:"next"`
	}

	if err := c.call(ctx, requestTimeout, http.MethodGet, "/proposals",
		url.Values{"queue": {"mine"}, "limit": {strconv.Itoa(maxList)}}, nil, 0, "", &answer); err != nil {
		return WaitingPage{}, err
	}

	if answer.Proposals == nil || answer.Counts.Mine == nil || *answer.Counts.Mine < 0 {
		return WaitingPage{}, errors.New("hepos Approvals did not say how many proposals wait")
	}

	return WaitingPage{
		Proposals: answer.Proposals, Total: *answer.Counts.Mine, More: answer.Next != "",
	}, nil
}

// Revision is GET /v1/proposals/{id}/revisions/{revision}.
func (c *Client) Revision(ctx context.Context, id, revision string) (Revision, error) {
	var r Revision

	err := c.call(ctx, requestTimeout, http.MethodGet, proposalPath(id)+"/revisions/"+url.PathEscape(revision),
		nil, nil, 0, "", &r)

	return r, err
}

// Wait is one long poll, GET /v1/proposals/{id}/revisions/{revision}/wait,
// held at most seconds (at most MaxWait).
func (c *Client) Wait(ctx context.Context, id, revision string, seconds int) (WaitAnswer, error) {
	var answer WaitAnswer

	seconds = max(0, min(seconds, MaxWait))

	err := c.call(ctx, time.Duration(seconds)*time.Second+requestTimeout, http.MethodGet,
		proposalPath(id)+"/revisions/"+url.PathEscape(revision)+"/wait",
		url.Values{"timeout": {strconv.Itoa(seconds)}}, nil, 0, "", &answer)

	return answer, err
}

// Answers is GET /v1/answers: what people said on proposals (at most
// MaxAnswerProposals) from since on, that instant included; a zero since
// reads from the first.
func (c *Client) Answers(ctx context.Context, proposals []string, since time.Time) (AnswerPage, error) {
	var page AnswerPage

	query := url.Values{"proposal": proposals}
	if !since.IsZero() {
		query.Set("since", since.UTC().Format(time.RFC3339Nano))
	}

	if err := c.call(ctx, requestTimeout, http.MethodGet, "/answers", query, nil, 0, "", &page); err != nil {
		return AnswerPage{}, err
	}

	if page.Answers == nil || page.Now.IsZero() {
		return AnswerPage{}, errors.New("hepos Approvals did not say what people answered")
	}

	return page, nil
}

// FeedbackImages is GET /v1/proposals/{id}/revisions/{revision}/feedback/{entry}:
// the screenshots of one answer, in the order its text names them.
func (c *Client) FeedbackImages(ctx context.Context, id, revision, entry string) ([]FeedbackImage, error) {
	var note struct {
		Images []FeedbackImage `json:"images"`
	}

	err := c.call(ctx, requestTimeout, http.MethodGet, proposalPath(id)+"/revisions/"+url.PathEscape(revision)+
		"/feedback/"+url.PathEscape(entry), nil, nil, 0, "", &note)

	return note.Images, err
}

// The kinds of Reply: what the agent did about a note, or what it asks.
const (
	ReplyDone     = "done"
	ReplyQuestion = "question"
	// MaxReplies bounds one Reply call, and MaxReplyText one reply's bytes.
	MaxReplies   = 20
	MaxReplyText = 1000
)

// Reply is what an agent says about one note a person left on the page. Note
// is the answer's ID, a colon and the note's number in it.
type Reply struct {
	Note string `json:"note"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Reply is PUT /v1/proposals/{id}/revisions/{revision}/replies: the console
// shows each reply where the person pointed, with revision, which must be the
// current one.
func (c *Client) Reply(ctx context.Context, id, revision string, replies []Reply) error {
	body, err := sonic.ConfigStd.Marshal(struct {
		Replies []Reply `json:"replies"`
	}{replies})
	if err != nil {
		return err
	}

	return c.call(
		ctx,
		requestTimeout,
		http.MethodPut,
		proposalPath(id)+"/revisions/"+url.PathEscape(revision)+"/replies",
		nil,
		bytes.NewReader(body),
		int64(len(body)),
		"application/json",
		nil,
	)
}

// Update is PATCH /v1/proposals/{id}: it changes an open proposal's metadata
// and webhook without a new revision.
func (c *Client) Update(ctx context.Context, id string, extras Extras) (Attached, error) {
	var attached Attached

	body, err := sonic.ConfigStd.Marshal(extras)
	if err != nil {
		return attached, err
	}

	err = c.call(ctx, requestTimeout, http.MethodPatch, proposalPath(id), nil, bytes.NewReader(body),
		int64(len(body)), "application/json", &attached)

	return attached, err
}

// SetIgnored is PUT, or DELETE, /v1/proposals/{id}/ignore: whether the
// signed-in person's own review queue leaves the proposal out.
func (c *Client) SetIgnored(ctx context.Context, id string, ignored bool) error {
	method := http.MethodDelete
	if ignored {
		method = http.MethodPut
	}

	return c.call(ctx, requestTimeout, method, proposalPath(id)+"/ignore", nil, nil, 0, "", nil)
}

// Withdraw is POST /v1/proposals/{id}/withdraw.
func (c *Client) Withdraw(ctx context.Context, id string) (Result, error) {
	var result Result

	err := c.call(ctx, requestTimeout, http.MethodPost, proposalPath(id)+"/withdraw", nil, nil, 0, "",
		&result)

	return result, err
}

// Gate is GET /v1/proposals/{id}/gate: the proposal's current revision as a
// gate sees it.
func (c *Client) Gate(ctx context.Context, id string) ([]GateEntry, error) {
	var answer struct {
		Proposals []GateEntry `json:"proposals"`
	}

	err := c.call(ctx, requestTimeout, http.MethodGet, proposalPath(id)+"/gate", nil, nil, 0, "", &answer)

	return answer.Proposals, err
}

// PullRequestGate is GET /v1/gate?repository=&pr=: every proposal linked to
// the pull request.
func (c *Client) PullRequestGate(ctx context.Context, pr PullRequest) ([]GateEntry, error) {
	var answer struct {
		Proposals []GateEntry `json:"proposals"`
	}

	err := c.call(ctx, requestTimeout, http.MethodGet, "/gate",
		url.Values{"repository": {pr.Repository}, "pr": {strconv.Itoa(pr.Number)}}, nil, 0, "", &answer)

	return answer.Proposals, err
}

// Projects is GET /v1/projects, sorted by name, then slug.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	var answer struct {
		Projects []Project `json:"projects"`
	}

	err := c.call(ctx, requestTimeout, http.MethodGet, "/projects", nil, nil, 0, "", &answer)

	return answer.Projects, err
}

// CreateProject is POST /v1/projects.
func (c *Client) CreateProject(ctx context.Context, body NewProject) (Project, error) {
	return c.sendProject(ctx, http.MethodPost, "/projects", body)
}

// UpdateProject is PATCH /v1/projects/{slug}; slug may be an alias.
func (c *Client) UpdateProject(ctx context.Context, slug string, body ProjectChange) (Project, error) {
	return c.sendProject(ctx, http.MethodPatch, projectPath(slug), body)
}

// MergeProject is POST /v1/projects/{slug}/merge: it answers the target.
func (c *Client) MergeProject(ctx context.Context, slug, into string) (Project, error) {
	return c.sendProject(ctx, http.MethodPost, projectPath(slug)+"/merge", struct {
		Into string `json:"into"`
	}{into})
}

// DeleteProject is DELETE /v1/projects/{slug}.
func (c *Client) DeleteProject(ctx context.Context, slug string) error {
	return c.call(ctx, requestTimeout, http.MethodDelete, projectPath(slug), nil, nil, 0, "", nil)
}

func (c *Client) sendProject(ctx context.Context, method, path string, body any) (Project, error) {
	payload, err := sonic.ConfigStd.Marshal(body)
	if err != nil {
		return Project{}, err
	}

	var project Project

	err = c.call(ctx, requestTimeout, method, path, nil, bytes.NewReader(payload), int64(len(payload)),
		"application/json", &project)

	return project, err
}

func projectPath(slug string) string { return "/projects/" + url.PathEscape(slug) }

func proposalPath(id string) string { return "/proposals/" + url.PathEscape(id) }

// call sends one request under timeout and decodes a 2xx answer into out,
// anything else into a *Problem.
func (c *Client) call(
	ctx context.Context,
	timeout time.Duration,
	method, path string,
	query url.Values,
	body io.Reader,
	size int64,
	contentType string,
	out any,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	target := c.origin + "/v1" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}

	if body != nil {
		request.ContentLength = size
		request.Header.Set("Content-Type", contentType)

		// A zero-length PUT uses NoBody, so net/http sends Content-Length: 0
		// instead of an unknown-length chunked upload.
		if size != 0 {
			request.Body = io.NopCloser(body)
		}

		// A nonempty body is read once and stays the caller's to close.
		request.GetBody = nil
	}

	bearer, err := c.bearer(ctx)
	if err != nil {
		return redactError(err, bearer)
	}

	if bearer == "" {
		return errors.New("hepos Approvals credential provider returned no credential")
	}

	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Accept", "application/json")

	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("reach hepos Approvals at %s: %w", c.origin, redactError(unwrapURL(err), bearer))
	}

	answer, readErr := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return fmt.Errorf("read hepos Approvals' answer: %w", redactError(err, bearer))
	}

	if response.StatusCode < 200 || response.StatusCode > 299 {
		problem := &Problem{}
		if sonic.ConfigStd.Unmarshal(answer, problem) != nil {
			problem = &Problem{}
		}

		problem.Status = response.StatusCode
		problem.Code = strings.ReplaceAll(problem.Code, bearer, "[redacted]")
		problem.Detail = strings.ReplaceAll(problem.Detail, bearer, "[redacted]")

		for i, missing := range problem.Missing {
			problem.Missing[i] = strings.ReplaceAll(missing, bearer, "[redacted]")
		}

		for i, project := range problem.Projects {
			problem.Projects[i] = ProjectRef{
				Slug: strings.ReplaceAll(project.Slug, bearer, "[redacted]"),
				Name: strings.ReplaceAll(project.Name, bearer, "[redacted]"),
			}
		}

		problem.Project = strings.ReplaceAll(problem.Project, bearer, "[redacted]")
		problem.Field = strings.ReplaceAll(problem.Field, bearer, "[redacted]")

		return problem
	}

	if out == nil {
		return nil
	}

	// A reflected credential is not proposal data and must not reach output.
	if containsCredential(answer, bearer) {
		return errors.New("hepos Approvals returned the request credential in its answer")
	}

	if err = sonic.ConfigStd.Unmarshal(answer, out); err != nil {
		return errors.New("hepos Approvals' answer is not the JSON hep expects")
	}

	return nil
}

// containsCredential checks the raw bytes first, then decoded JSON strings
// when escapes could have hidden part of the credential.
func containsCredential(answer []byte, bearer string) bool {
	if bytes.Contains(answer, []byte(bearer)) {
		return true
	}

	if bytes.IndexByte(answer, '\\') < 0 {
		return false
	}

	start, escaped := -1, false

	for i := 0; i < len(answer); i++ {
		switch answer[i] {
		case '"':
			if start < 0 {
				start = i

				continue
			}

			if escaped {
				var text string
				if sonic.ConfigStd.Unmarshal(answer[start:i+1], &text) != nil || strings.Contains(text, bearer) {
					return true
				}
			}

			start, escaped = -1, false
		case '\\':
			if start >= 0 {
				escaped = true
				i++ // An escaped quote does not end the string.
			}
		}
	}

	return false
}

// unwrapURL drops the request method and URL; the error already names the origin.
func unwrapURL(err error) error {
	if u, ok := errors.AsType[*url.Error](err); ok {
		return u.Err
	}

	return err
}

// redactError preserves the cause unless its text contains the credential.
func redactError(err error, bearer string) error {
	if text := err.Error(); bearer != "" && strings.Contains(text, bearer) {
		return errors.New(strings.ReplaceAll(text, bearer, "[redacted]"))
	}

	return err
}

// cleanProblemText drops terminal controls and formatting and limits output bytes.
func cleanProblemText(text string, limit int) string {
	var b strings.Builder

	for _, r := range text {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}

		if b.Len()+utf8.RuneLen(r) > limit {
			break
		}

		b.WriteRune(r)
	}

	return b.String()
}
