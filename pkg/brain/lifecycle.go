package brain

import (
	"context"
	"net/http"
	"strings"

	"github.com/bytedance/sonic"
)

// Revise applies an item lifecycle operation to exactly the entry tag the
// person was shown, sent back unchanged. Retire addresses a vault path; the
// other operations address stable IDs. A restore that needs approval returns
// a *ProposalReceipt error.
func (c *Client) Revise(
	ctx context.Context,
	bearer, action, target, match string,
) (Receipt, error) {
	if !ValidETag(match) {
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
		return Receipt{ID: target, State: "confirmed", ETag: match}, nil
	case http.StatusAccepted:
		return Receipt{}, proposalReceipt(data, reply)
	}

	var receipt Receipt
	if sonic.Unmarshal(data, &receipt) != nil || !ValidID(receipt.ID) || receipt.Revision < 1 ||
		receipt.State == "" {
		return Receipt{}, ErrResponse
	}

	if receipt.ETag = reply.Get("ETag"); receipt.ETag != "" && !SameETag(receipt.ETag, receipt.Head) {
		return Receipt{}, ErrResponse
	}

	return receipt, nil
}
