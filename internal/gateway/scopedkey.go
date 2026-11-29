package gateway

import (
	"bytes"
	"io"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/hepdevorg/accounts/client/scopedkey"
)

// ScopedKeyPrefix starts every scoped workspace key (accounts ADR 0015), and
// ScopedKeyLength is its length in bytes.
const (
	ScopedKeyPrefix = scopedkey.Prefix
	ScopedKeyLength = scopedkey.Length
)

// maxProblem bounds the problem answer read for its grant.
const maxProblem = 64 << 10

// ScopedKeyShape reports whether key has a scoped workspace key's shape:
// scopedkey.Prefix, then base64url characters to scopedkey.Length bytes. It
// checks the shape only; the product decides whether the key is valid.
func ScopedKeyShape(key []byte) bool {
	if len(key) != scopedkey.Length || !bytes.HasPrefix(key, []byte(scopedkey.Prefix)) {
		return false
	}

	for _, c := range key[len(scopedkey.Prefix):] {
		if !base64URL(c) {
			return false
		}
	}

	return true
}

func base64URL(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_'
}

// KeysPage is where a person creates scoped workspace keys: the Accounts
// console's API keys page of their workspace.
func (p Profile) KeysPage() string {
	if p.AccountsConsole == "" {
		return "Accounts → Workspace → API keys"
	}

	return "Accounts → Workspace → API keys (" + p.AccountsConsole + ")"
}

// RequiredGrant is the grant a 403 problem answer names (code
// grant_required, accounts ADR 0015), when the catalog knows it; anything
// else is "", so server text is never repeated.
func RequiredGrant(body []byte) string {
	var problem struct {
		Code  string `json:"code"`
		Grant string `json:"grant"`
	}

	if sonic.Unmarshal(body, &problem) != nil || problem.Code != "grant_required" {
		return ""
	}

	if _, known := scopedkey.Lookup(problem.Grant); !known {
		return ""
	}

	return problem.Grant
}

// PeekRequiredGrant reads the grant a 403 response names and leaves the
// whole body readable again.
func PeekRequiredGrant(response *http.Response) string {
	if response.StatusCode != http.StatusForbidden || response.Body == nil {
		return ""
	}

	head, err := io.ReadAll(io.LimitReader(response.Body, maxProblem))
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), response.Body), response.Body}

	if err != nil {
		return ""
	}

	return RequiredGrant(head)
}
