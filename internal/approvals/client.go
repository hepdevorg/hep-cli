package approvals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/hepdevorg/hepos-approvals/client/manifest"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// requestTimeout bounds one ordinary call to the api.
	requestTimeout = 30 * time.Second
	// uploadTimeout bounds one artifact upload (at most 20 MiB).
	uploadTimeout = 5 * time.Minute
	// MaxWait is the longest long poll the api holds one call (seconds).
	MaxWait = 60
	// maxAnswer bounds what hep reads from the api: a revision view carries
	// its manifest (at most 1 MiB) and its decisions.
	maxAnswer = 8 << 20
	// maxDetail bounds the problem detail hep prints.
	maxDetail = 512
)

// The verdicts of a revision (spec "Verdict").
const (
	Pending          = "pending"
	Approved         = "approved"
	ChangesRequested = "changes_requested"
	Superseded       = "superseded"
	Withdrawn        = "withdrawn"
	Invalidated      = "invalidated"
)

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
		Verdict   string   `json:"verdict"`
		Approvals int      `json:"approvals"`
		Decisions []string `json:"decisions"`
	}

	// Submitter names who submitted a revision.
	Submitter struct {
		Kind      string `json:"kind"`
		ID        string `json:"id"`
		OwnerName string `json:"owner_name,omitempty"`
	}

	// RevisionSummary is one revision of a proposal's history.
	RevisionSummary struct {
		SubmittedAt    time.Time `json:"submitted_at"`
		Submitter      Submitter `json:"submitter"`
		Revision       string    `json:"revision"`
		EvidenceDigest string    `json:"evidence_digest"`
		Verdict        string    `json:"verdict"`
		EvidenceState  string    `json:"evidence_state"`
		CarriedFrom    string    `json:"carried_from,omitempty"`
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
		Verdict         string            `json:"verdict"`
		Tally           Tally             `json:"tally"`
		Revisions       []RevisionSummary `json:"revisions"`
		PullRequests    []PullRequest     `json:"pull_requests"`
		Blocks          []string          `json:"blocks"`
		Version         int64             `json:"version"`
	}

	// Decision is one person's decision on a revision (or the carry-over
	// of earlier approvals).
	Decision struct {
		At           time.Time `json:"at"`
		Decision     string    `json:"decision"`
		DeciderName  string    `json:"decider_name,omitempty"`
		Role         string    `json:"role,omitempty"`
		Comment      string    `json:"comment,omitempty"`
		FromRevision string    `json:"from_revision,omitempty"`
	}

	// PolicyRef is the policy version a revision is bound to.
	PolicyRef struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Version  int    `json:"version"`
		Required int    `json:"required"`
	}

	// Revision is GET /v1/proposals/{id}/revisions/{revision}, without the
	// manifest and the attestations hep does not show.
	Revision struct {
		RevisionSummary

		ProposalID string             `json:"proposal_id"`
		Repository string             `json:"repository"`
		Commit     string             `json:"commit"`
		Covered    []manifest.Covered `json:"covered"`
		Policy     PolicyRef          `json:"policy"`
		Tally      Tally              `json:"tally"`
		Decisions  []Decision         `json:"decisions"`
		Current    bool               `json:"current"`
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
		// Required are the paths the repository's rule covers and Missing
		// those of them the capture does not name; nil Missing: the api did
		// not say.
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
		Revision   string `json:"revision"`
		Verdict    string `json:"verdict"`
		Superseded bool   `json:"superseded"`
		TimedOut   bool   `json:"timed_out"`
	}

	// Submission is the body of a revision's submission.
	Submission struct {
		Manifest json.RawMessage `json:"manifest"`
		PR       *PullRequest    `json:"pr,omitempty"`
		Blocks   []string        `json:"blocks,omitempty"`
		// Project labels the proposal: nil keeps its label, "" clears it.
		Project *string `json:"project,omitempty"`
	}
)

// Problem is an RFC 9457 problem the api answered.
type Problem struct {
	Code    string   `json:"code"`
	Detail  string   `json:"detail"`
	Missing []string `json:"missing"`
	Status  int      `json:"-"`
}

func (p *Problem) Error() string {
	text := "hepos Approvals answered HTTP " + strconv.Itoa(p.Status)
	if code := gateway.Clean(p.Code, 64); code != "" {
		text += " (" + code + ")"
	}

	if detail := gateway.Clean(p.Detail, maxDetail); detail != "" {
		text += ": " + detail
	}

	return text
}

// MissingArtifacts is the code of a submission whose artifacts are not all
// uploaded yet.
const MissingArtifacts = "missing_artifacts"

// Client calls one environment's API with a key or a person's access token.
type Client struct {
	// HTTP must not follow redirects: the credential goes to the API only.
	HTTP *http.Client
	// API is the api plane's origin.
	API string
	// Bearer returns the credential for the next request, without retrying any request.
	Bearer func(context.Context) (string, error)
}

// Submit is PUT /v1/proposals/{id}/revisions/{revision}.
func (c *Client) Submit(ctx context.Context, id, revision string, body Submission) (Result, error) {
	payload, err := sonic.Marshal(body)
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

	return p, c.call(ctx, requestTimeout, http.MethodGet, proposalPath(id), nil, nil, 0, "", &p)
}

// Revision is GET /v1/proposals/{id}/revisions/{revision}.
func (c *Client) Revision(ctx context.Context, id, revision string) (Revision, error) {
	var r Revision

	return r, c.call(ctx, requestTimeout, http.MethodGet, proposalPath(id)+"/revisions/"+url.PathEscape(revision),
		nil, nil, 0, "", &r)
}

// Wait is one long poll, GET /v1/proposals/{id}/revisions/{revision}/wait,
// held at most seconds (at most MaxWait).
func (c *Client) Wait(ctx context.Context, id, revision string, seconds int) (WaitAnswer, error) {
	var answer WaitAnswer

	seconds = max(0, min(seconds, MaxWait))

	return answer, c.call(ctx, time.Duration(seconds)*time.Second+requestTimeout, http.MethodGet,
		proposalPath(id)+"/revisions/"+url.PathEscape(revision)+"/wait",
		url.Values{"timeout": {strconv.Itoa(seconds)}}, nil, 0, "", &answer)
}

// Withdraw is POST /v1/proposals/{id}/withdraw.
func (c *Client) Withdraw(ctx context.Context, id string) (Result, error) {
	var result Result

	return result, c.call(ctx, requestTimeout, http.MethodPost, proposalPath(id)+"/withdraw", nil, nil, 0, "",
		&result)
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

	target := c.API + "/v1" + path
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
		// The body is read once (a request is never replayed) and stays the
		// caller's to close.
		request.Body, request.GetBody = io.NopCloser(body), nil
	}

	bearer, err := c.Bearer(ctx)
	if err != nil {
		return err
	}

	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Accept", "application/json")

	response, err := c.HTTP.Do(request)
	if err != nil {
		return fmt.Errorf("reach hepos Approvals at %s: %w", c.API, redactError(unwrapURL(err), bearer))
	}

	answer, readErr := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return fmt.Errorf("read hepos Approvals' answer: %w", redactError(err, bearer))
	}

	if response.StatusCode < 200 || response.StatusCode > 299 {
		problem := &Problem{}
		if sonic.Unmarshal(answer, problem) != nil {
			problem = &Problem{}
		}

		problem.Status = response.StatusCode
		problem.Code = strings.ReplaceAll(problem.Code, bearer, "[redacted]")
		problem.Detail = strings.ReplaceAll(problem.Detail, bearer, "[redacted]")

		return problem
	}

	if out == nil {
		return nil
	}

	// A reflected credential is not proposal data and must not reach output.
	if containsCredential(answer, bearer) {
		return errors.New("hepos Approvals returned the request credential in its answer")
	}

	if err = sonic.Unmarshal(answer, out); err != nil {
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
				if sonic.Unmarshal(answer[start:i+1], &text) != nil || strings.Contains(text, bearer) {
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

// unwrapURL drops a *url.Error's method and URL: the URL is the api's, which
// the message already names.
func unwrapURL(err error) error {
	if u, ok := errors.AsType[*url.Error](err); ok {
		return u.Err
	}

	return err
}

// redactError preserves the cause unless its text contains the credential.
func redactError(err error, bearer string) error {
	if text := err.Error(); strings.Contains(text, bearer) {
		return errors.New(strings.ReplaceAll(text, bearer, "[redacted]"))
	}

	return err
}
