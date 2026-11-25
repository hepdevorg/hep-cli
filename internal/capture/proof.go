package capture

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

// BuildProofPath is where a preview server answers which commit it serves:
// GET answers {"commit": "<40 lowercase hex>"} (hep's build-proof contract).
const BuildProofPath = "/api/build-proof"

const (
	proofTimeout = 10 * time.Second
	maxProof     = 64 << 10
)

// BuildProof asks the preview server of target which commit it serves. The
// server is a loopback one; a redirect is refused.
func BuildProof(ctx context.Context, client *http.Client, target *url.URL) (string, error) {
	if !Loopback(target) {
		return "", fmt.Errorf("%w: capture URLs are http(s) loopback URLs without credentials", ErrRefused)
	}

	ctx, cancel := context.WithTimeout(ctx, proofTimeout)
	defer cancel()

	proof := url.URL{Scheme: target.Scheme, Host: target.Host, Path: BuildProofPath}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, proof.String(), nil)
	if err != nil {
		return "", err
	}

	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	transport := pinLocalhost(client.Transport)
	defer transport.CloseIdleConnections()

	pinned.Transport = transport

	response, err := pinned.Do(request)
	if err != nil {
		hint := ""
		if strings.EqualFold(target.Hostname(), "localhost") {
			hint = " (hep reaches localhost at 127.0.0.1; a server only on [::1] needs the URL http://[::1]:<port>)"
		}

		return "", fmt.Errorf("%w: the preview at %s does not answer %s%s", ErrRefused, target.Host, BuildProofPath,
			hint)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxProof))
	err = errors.Join(err, response.Body.Close())

	var answer struct {
		Commit string `json:"commit"`
	}

	if err != nil || response.StatusCode != http.StatusOK || sonic.Unmarshal(body, &answer) != nil ||
		!isCommit(answer.Commit) {
		return "", fmt.Errorf(`%w: the preview at %s answers no build proof: GET %s must answer {"commit": "<HEAD>"}`,
			ErrRefused, target.Host, BuildProofPath)
	}

	return answer.Commit, nil
}

// pinLocalhost is base (or the default transport) dialing localhost at
// 127.0.0.1, as Chrome resolves it during a capture, keeping the host for
// HTTP and TLS.
func pinLocalhost(base http.RoundTripper) *http.Transport {
	transport, ok := base.(*http.Transport)
	if !ok || transport == nil {
		transport, _ = http.DefaultTransport.(*http.Transport) //nolint:errcheck // the standard library's.
	}

	pinned := transport.Clone()
	dial := pinned.DialContext

	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}

	pinned.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(address); err == nil && strings.EqualFold(host, "localhost") {
			address = net.JoinHostPort("127.0.0.1", port)
		}

		return dial(ctx, network, address)
	}

	return pinned
}

func isCommit(s string) bool {
	if len(s) != 40 {
		return false
	}

	for i := range len(s) {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}

	return true
}
