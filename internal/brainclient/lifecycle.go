package brainclient

import (
	"context"
	"net/http"
	"regexp"
	"strconv"

	"github.com/bytedance/sonic"
)

var revisionETag = regexp.MustCompile(`^"[1-9][0-9]*"$`)

// Revise applies an item lifecycle operation to exactly the quoted revision.
// Retire addresses a vault path; the other operations address stable IDs.
func (c *Client) Revise(
	ctx context.Context,
	bearer, action, target, match, to string,
	keepLocal bool,
) (Receipt, error) {
	if !revisionETag.MatchString(match) {
		return Receipt{}, ErrResponse
	}

	revision, err := strconv.ParseInt(match[1:len(match)-1], 10, 64)
	if err != nil {
		return Receipt{}, ErrResponse
	}

	method := http.MethodPost

	path := "/v1/items/" + target + ":" + action
	if action == "retire" {
		if !ValidPath(target) {
			return Receipt{}, ErrResponse
		}

		method, path = http.MethodDelete, "/v1/vault"+target
	} else if !ValidID(target) {
		return Receipt{}, ErrResponse
	}

	headers := http.Header{"Accept": {jsonType}, "If-Match": {match}}

	var (
		body     []byte
		statuses []int
	)

	switch action {
	case "retire", "restore":
		statuses = []int{http.StatusOK, http.StatusAccepted}
	case "confirm":
		statuses = []int{http.StatusNoContent}
	case "promote":
		if !ValidScope(to) {
			return Receipt{}, ErrResponse
		}

		var err error

		body, err = sonic.Marshal(struct {
			To        string `json:"to"`
			KeepLocal bool   `json:"keep_local,omitempty"`
		}{to, keepLocal})
		if err != nil {
			return Receipt{}, err
		}

		headers.Set("Content-Type", jsonType)

		statuses = []int{http.StatusAccepted}
	default:
		return Receipt{}, ErrResponse
	}

	data, reply, status, err := c.exchange(ctx, method, path, bearer, body, headers, statuses...)
	if err != nil {
		return Receipt{}, err
	}

	switch status {
	case http.StatusNoContent:
		return Receipt{ID: target, Revision: revision, State: "confirmed", ETag: match}, nil
	case http.StatusAccepted:
		var proposal struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		if sonic.Unmarshal(data, &proposal) != nil || !ValidID(proposal.ID) || !validProposalState(proposal.State) {
			return Receipt{}, ErrResponse
		}

		return Receipt{}, &PendingWrite{proposal.ID, proposal.State, reply.Get("Idempotent-Replayed") == "true"}
	default:
		var receipt Receipt
		if sonic.Unmarshal(data, &receipt) != nil || !ValidID(receipt.ID) || receipt.Revision < 1 ||
			receipt.State == "" {
			return Receipt{}, ErrResponse
		}

		receipt.ETag = reply.Get("ETag")

		return receipt, nil
	}
}
