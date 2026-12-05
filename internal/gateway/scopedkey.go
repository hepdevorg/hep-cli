package gateway

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/hepdevorg/accounts/client/scopedkey"

	"github.com/hepdevorg/hep-cli/internal/credentials"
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

// SaveKey stores a product's scoped key under name. Like the sign-in, it is
// marked first when it goes to the OS credential store, so an unreachable
// store later is told apart from no key.
func (s *Service) SaveKey(name string, key []byte, allowFile bool) (credentials.Location, error) {
	unlock, err := s.lockKey(name)
	if err != nil {
		return "", err
	}
	defer unlock()

	return s.saveMarked(s.keyCredentials(), name, key, allowFile)
}

// LoadKey reads the product key stored under name. found is false only when
// there is provably none: the store holds none, or it does not answer and hep
// never put the key there. A key that may sit in an unreachable store is an
// error, never a reason to use another credential.
func (s *Service) LoadKey(name string) (key []byte, found bool, err error) {
	key, _, err = s.Store.Load(name)

	switch {
	case err == nil:
		return key, true, nil
	case errors.Is(err, credentials.ErrNotFound),
		errors.Is(err, credentials.ErrUnavailable) && !s.keyCredentials().marked(name):
		return nil, false, nil
	default:
		return nil, false, err
	}
}

// DeleteKey deletes the product key stored under name, and a marker left
// without one; deleted is whether there may have been a key. A key in an
// unreachable store is an error.
func (s *Service) DeleteKey(name string) (deleted bool, err error) {
	unlock, err := s.lockKey(name)
	if err != nil {
		return false, err
	}
	defer unlock()

	if _, deleted, err = s.LoadKey(name); err != nil {
		return false, err
	}

	if !deleted && !s.keyCredentials().marked(name) {
		return false, nil
	}

	return deleted, s.deleteMarked(s.keyCredentials(), name)
}

// lockKey serializes, across hep processes, the saves and deletes of the key
// name with its keyring marker, so a delete never unmarks a key a concurrent
// save just stored.
func (s *Service) lockKey(name string) (func(), error) {
	file, err := lockNamed(s.Dir, name+".lock", "storing or deleting the stored "+name+" key")
	if err != nil {
		return nil, err
	}

	return func() { unlock(file) }, nil
}
