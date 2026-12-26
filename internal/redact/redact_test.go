package redact_test

import (
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/redact"
)

// invented builds a value with a key's shape that is nobody's: written out, a
// secret scanner would take it for one.
func invented(prefix string, n int) string {
	const alphabet = "aB3dE5gH7jK9mN2pQ4rS6tU8vW1xY0zA"

	return prefix + strings.Repeat(alphabet, n/len(alphabet)+1)[:n]
}

// Every kind of credential a person pastes or an assistant repeats is gone, and
// the sentence around it stays.
func TestConversationTakesCredentialsOut(t *testing.T) {
	t.Parallel()

	key := invented("", 40)
	pem := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + invented("", 64) + "\n" + invented("", 64) + "\n"

	for name, c := range map[string]struct{ before, secret, after string }{
		"hepos key":             {"use ", invented("hep_", 88), " for QA"},
		"retired hepos key":     {"use ", invented("hep-v1-", 43), " for QA"},
		"openai":                {"key ", invented("sk-proj-", 40), ", then run"},
		"anthropic":             {"key ", invented("sk-ant-api03-", 60), "."},
		"github":                {"it printed ", invented("ghp_", 36), " twice"},
		"github fine":           {"it printed ", invented("github_pat_", 60), " twice"},
		"gitlab":                {"it printed ", invented("glpat-", 20), " twice"},
		"slack":                 {"it printed ", invented("xoxb-", 40), " twice"},
		"aws id":                {"it printed ", "AKIA" + strings.Repeat("Q7", 8), " twice"},
		"aws secret":            {"it printed ", invented("", 17) + "/" + invented("", 10) + "+" + invented("", 11), " twice"},
		"google":                {"it printed ", invented("AIza", 35), " twice"},
		"google refresh":        {"it printed ", invented("1//0", 40), " twice"},
		"stripe":                {"it printed ", invented("sk_live_", 24), " twice"},
		"telegram":              {"it printed ", "123456789:" + invented("", 35), " twice"},
		"coolify":               {"it printed ", "12|" + key, " twice"},
		"jwt":                   {"it printed ", "eyJ" + invented("", 20) + "." + invented("", 30) + "." + invented("", 30), " twice"},
		"bearer":                {"Authorization: ", "Bearer " + invented("", 30), " and"},
		"basic":                 {"with ", "Authorization: Basic " + invented("", 24) + "==", " and"},
		"private key":           {"this one\n", pem + "-----END OPENSSH PRIVATE KEY-----", "\nis old"},
		"cut private key":       {"this one\n", pem, ""},
		"url password":          {"postgres://", "ada:s3cr/et@", "db.example.test/app"},
		"url token":             {"https://example.test/cb?x=1&code=", "4fb2a", "&y=2"},
		"password":              {"the password is ", "hunter", ", change it"},
		"password colon":        {"password: ", "correct-horse", " ok"},
		"password env":          {"DB_PASSWORD=", "hunter2", " make"},
		"password json":         {`{"password": "`, "hunter2", `"}`},
		"password to":           {"set the password to ", "hunter2", " today"},
		"senha":                 {"a senha é ", "cavalo-certo", " por enquanto"},
		"api key":               {"API_KEY=", "9f8e7d6c5b", " make"},
		"uuid secret":           {"client_secret: ", "0b8f5c1e-1111-4222-8333-444455556666", " ok"},
		"device code":           {"enter ", "WDJB-MJHT", " there"},
		"device code digits":    {"enter ", "K7P2-9QXM", " there"},
		"recovery codes":        {"keep ", "A1B2C-D3E4F-G5H6J", " safe"},
		"sign-in code":          {"the code is ", "482913", " now"},
		"código":                {"o código: ", "482913", " agora"},
		"hex key":               {"it printed ", strings.Repeat("0a1b2c3d", 8), " twice"},
		"small letters, digits": {"it printed ", strings.Repeat("a1b2x9k3z7", 4), " twice"},
	} {
		got := redact.Conversation(c.before + c.secret + c.after)
		if strings.Contains(got, c.secret) || !strings.Contains(got, redact.Mark) {
			t.Errorf("%s: a secret stayed: %q", name, got)
		}

		// The words around it stay, but for a header's name.
		if !strings.HasPrefix(got, c.before) && name != "bearer" || !strings.HasSuffix(got, c.after) {
			t.Errorf("%s: the words around it changed: %q", name, got)
		}
	}
}

// A message that is nothing but a code, and an answer to a form that asked for
// a secret, are masked whole.
func TestCodesOnTheirOwn(t *testing.T) {
	t.Parallel()

	for _, message := range []string{"482913", " WDJB-MJHT\n", "x7k2p9", "1234-5678"} {
		if got := redact.Conversation(message); got != redact.Mark {
			t.Errorf("Conversation(%q) = %q", message, got)
		}
	}

	for question, answer := range map[string]string{
		"Paste the code from the browser": "wxyz", "Qual é a senha do banco?": "cavalo", "API key": "abcdefgh",
	} {
		if got := redact.Answer(question, answer); got != redact.Mark {
			t.Errorf("Answer(%q, %q) = %q", question, answer, got)
		}
	}

	if got := redact.Answer("Which database?", "PostgreSQL"); got != "PostgreSQL" {
		t.Errorf("an ordinary answer changed: %q", got)
	}
}

// What decisions are made of stays readable: commits, ids, versions, paths,
// names, and sentences about secrets that hold none.
func TestConversationKeepsOrdinaryText(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"The password is stored in the keychain, never in a file.",
		"A token is short: the token expires after an hour, and the secret is never printed.",
		"a senha não é salva, e o token é renovado",
		"Merged 1547e81e4b0f4bd9f1c2a3b4c5d6e7f8a9b0c1d2 into feat/next",
		"session 019c625b-b900-7000-8000-000000000001, PR #238, v0.1.34, ADR 0008",
		"internal/gateway/harness_logout_internal_test.go:120 and github.com/hepdevorg/hep-cli/internal/credentials",
		"exit code 1, status code 404, error code: blocked",
		"UTF-8, SHA-256, READ-ONLY, basic functionality, global-configuration, claude-opus-4-6-20261101",
		"password: string; token := newToken(ctx); apiKey = process.env.KEY",
		"https://example.test/a/b?page=2#section",
		"set HEP_BRAIN_API_KEY and HEP_TODO_API_URL, id=019c625b-b900-7000-8000-000000000001",
		"HEP_TOKEN_FILE=/home/ada/src/client-a/wt/feat-2/tmp/token-file-2026, /src/App/Main2/View3/Item4/Row5/Cell6",
		"não, ação e coração 🚀",
		"",
	} {
		if got := redact.Conversation(text); got != text {
			t.Errorf("Conversation changed ordinary text:\n got %q\nwant %q", got, text)
		}
	}
}
