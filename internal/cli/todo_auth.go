package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	heptclient "github.com/hepdevorg/hept/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const todoKeyVariable = "HEP_TODO_API_KEY"

// A 503 answer with a short Retry-After is retried at most todoRetries times
// (accounts ADR 0015: a key check that cannot tell is retryable, never a
// denial); a longer Retry-After is reported instead.
const (
	todoRetries       = 2
	todoMaxRetryAfter = 5 * time.Second
	// maxDrain bounds what is read from a retried answer to reuse its
	// connection.
	maxDrain = 64 << 10
)

// TodoHooks overrides Todo's compiled-in endpoints, transport and device clock in tests.
type TodoHooks struct {
	APIURL string
	Issuer string
	HTTP   *http.Client
	Now    func() time.Time
	// Sleep replaces the wait between device sign-in polls and before a
	// retried 503.
	Sleep func(context.Context, time.Duration) error
}

// todoAuth is how a Todo command authenticates, so its errors name the
// remedy that fits.
type todoAuth struct {
	// transport is the Todo API transport, which keeps a 403's grant.
	transport *todoTransport
	// keys is where scoped workspace keys are made.
	keys string
	// key: the command sends a scoped workspace key, not a sign-in's token.
	key bool
}

func todoProfile(env *Env, envName string) (gateway.Profile, error) {
	profile, err := gateway.LookupProfile(envName)
	if err != nil {
		return gateway.Profile{}, exit.With(exit.Usage, err)
	}

	if hooks := env.Todo; hooks != nil {
		if hooks.APIURL != "" {
			profile.TodoAPI = hooks.APIURL
		}

		if hooks.Issuer != "" {
			profile.Issuer = hooks.Issuer
		}
	}

	return profile.ForTodo(), nil
}

// todoHTTP is the Todo API's HTTP client: it refuses redirects, retries a
// 503 shortly and keeps the grant a 403 names.
func todoHTTP(env *Env, timeout time.Duration) (*http.Client, *todoTransport) {
	client := &http.Client{Timeout: timeout}
	if env.Todo != nil && env.Todo.HTTP != nil {
		*client = *env.Todo.HTTP
	}

	transport := &todoTransport{base: client.Transport, sleep: gateway.Sleep, now: time.Now}
	if transport.base == nil {
		transport.base = http.DefaultTransport
	}

	if env.Todo != nil && env.Todo.Sleep != nil {
		transport.sleep = env.Todo.Sleep
	}

	if env.Todo != nil && env.Todo.Now != nil {
		transport.now = env.Todo.Now
	}

	client.Transport = transport
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for Todo requests")
	}

	return client, transport
}

// todoTransport retries a 503 whose Retry-After is short, and records the
// grant a 403 grant_required answer names, which hept's client drops.
type todoTransport struct {
	base  http.RoundTripper
	sleep func(context.Context, time.Duration) error
	now   func() time.Time
	grant atomic.Pointer[string]
}

func (t *todoTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		response, err := t.base.RoundTrip(request)
		if err != nil {
			return nil, err
		}

		wait, retry := t.retryAfter(response, attempt)
		if retry && request.Body != nil && request.Body != http.NoBody && request.GetBody == nil {
			retry = false
		}

		if !retry {
			if grant := gateway.PeekRequiredGrant(response); grant != "" {
				t.grant.Store(&grant)
			}

			return response, nil
		}

		_, err = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrain))
		if err = errors.Join(err, response.Body.Close()); err != nil {
			return nil, err
		}

		if err = t.sleep(request.Context(), wait); err != nil {
			return nil, err
		}

		next := request.Clone(request.Context())
		if request.GetBody != nil {
			if next.Body, err = request.GetBody(); err != nil {
				return nil, err
			}
		}

		request = next
	}
}

// requiredGrant is the catalog grant the last 403 answer named, or "".
func (t *todoTransport) requiredGrant() string {
	if grant := t.grant.Load(); grant != nil {
		return *grant
	}

	return ""
}

// retryAfter is how long to wait before retrying response, when it is a 503
// whose Retry-After (seconds or an HTTP date) is at most todoMaxRetryAfter
// away and attempts remain.
func (t *todoTransport) retryAfter(response *http.Response, attempt int) (time.Duration, bool) {
	if response.StatusCode != http.StatusServiceUnavailable || attempt >= todoRetries {
		return 0, false
	}

	value := response.Header.Get("Retry-After")

	var wait time.Duration

	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 || seconds > int(todoMaxRetryAfter/time.Second) {
			return 0, false
		}

		wait = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		wait = max(at.Sub(t.now()), 0)
	} else {
		return 0, false
	}

	return wait, wait <= todoMaxRetryAfter
}

func todoSessionService(env *Env, cmd *cobra.Command) (*gateway.Service, error) {
	if hooks := env.Todo; hooks != nil {
		return productSessionService(env, cmd, hooks.HTTP, hooks.Now, hooks.Sleep)
	}

	return productSessionService(env, cmd, nil, nil, nil)
}

// todoClient authenticates with HEP_TODO_API_KEY, else the key `hep login
// --product todo --auth key` stored, else Todo's own sign-in.
func todoClient(env *Env, cmd *cobra.Command, envName string) (*heptclient.Client, todoAuth, error) {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return nil, todoAuth{}, err
	}

	key, found, err := envAPIKey(env, todoKeyVariable, profile)
	if err != nil {
		return nil, todoAuth{}, err
	}

	if found {
		client, auth := todoClientWithCredential(env, profile, string(key), true)

		return client, auth, nil
	}

	service, err := todoSessionService(env, cmd)
	if err != nil {
		return nil, todoAuth{}, err
	}

	if key, found, err = storedAPIKey(service, profile, gateway.AudienceTodo); err != nil {
		return nil, todoAuth{}, err
	}

	if found {
		client, auth := todoClientWithCredential(env, profile, string(key), true)

		return client, auth, nil
	}

	return todoClientWithPerson(env, cmd, service, profile)
}

// todoPersonClient authenticates with Todo's own sign-in only, for what only
// a person can do.
func todoPersonClient(env *Env, cmd *cobra.Command, envName string) (*heptclient.Client, todoAuth, error) {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return nil, todoAuth{}, err
	}

	service, err := todoSessionService(env, cmd)
	if err != nil {
		return nil, todoAuth{}, err
	}

	return todoClientWithPerson(env, cmd, service, profile)
}

func todoClientWithPerson(
	env *Env, cmd *cobra.Command, service *gateway.Service, profile gateway.Profile,
) (*heptclient.Client, todoAuth, error) {
	minted, err := service.Mint(cmd.Context(), profile, gateway.AudienceTodo, "", "")
	if err != nil {
		return nil, todoAuth{}, err
	}

	client, auth := todoClientWithCredential(env, profile, minted.Access.Token, false)

	return client, auth, nil
}

func todoClientWithCredential(
	env *Env, profile gateway.Profile, credential string, key bool,
) (*heptclient.Client, todoAuth) {
	httpClient, transport := todoHTTP(env, 90*time.Second)

	return heptclient.New(profile.TodoAPI, credential, heptclient.WithHTTPClient(httpClient)),
		todoAuth{transport: transport, keys: profile.KeysPage(), key: key}
}
