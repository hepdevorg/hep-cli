package brain

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
)

var revisionETag = regexp.MustCompile(`^"[1-9][0-9]*"$`)

// Revise applies an item lifecycle operation to exactly the quoted revision.
// Retire addresses a vault path; the other operations address stable IDs.
// A restore that needs approval returns a *ProposalReceipt error.
func (c *Client) Revise(
	ctx context.Context,
	bearer, action, target, match string,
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
		if !ValidPath(target) || (!strings.HasPrefix(target, "/me/") && !strings.HasPrefix(target, "/people/")) {
			return Receipt{}, ErrResponse
		}

		method, path = http.MethodDelete, "/v1/vault"+target
	} else if !ValidID(target) {
		return Receipt{}, ErrResponse
	}

	headers := http.Header{"Accept": {jsonType}, "If-Match": {match}}

	expected := []int{http.StatusOK}

	switch action {
	case "retire":
	case "restore":
		expected = append(expected, http.StatusAccepted)
	case "confirm":
		expected = []int{http.StatusNoContent}
	default:
		return Receipt{}, ErrResponse
	}

	data, reply, status, err := c.exchange(ctx, method, path, bearer, nil, headers, expected...)
	if err != nil {
		return Receipt{}, err
	}

	switch status {
	case http.StatusNoContent:
		return Receipt{ID: target, Revision: revision, State: "confirmed", ETag: match}, nil
	case http.StatusAccepted:
		return Receipt{}, proposalReceipt(data, reply)
	}

	var receipt Receipt
	if sonic.Unmarshal(data, &receipt) != nil || !ValidID(receipt.ID) || receipt.Revision < 1 ||
		receipt.State == "" {
		return Receipt{}, ErrResponse
	}

	receipt.ETag = reply.Get("ETag")

	return receipt, nil
}
