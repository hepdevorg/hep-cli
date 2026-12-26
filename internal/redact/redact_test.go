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

// The forms a review found: a name next to the secret is enough, whatever is
// between them and whatever characters the secret has.
func TestConversationMasksNamedSecretsInEveryForm(t *testing.T) {
	t.Parallel()

	const word = "kum-quat"

	for _, c := range []struct{ before, secret, after string }{
		{"DB_PASS=", word, " make"},
		{"SMTP_PASS=", "x!", " make"},
		{"pw: ", word, ""},
		{"pass: ", word, " ok"},
		{"PWD_ADMIN_PW=", word, ""},
		{"API_KEY=", "abcd", " make"},
		{`{\"password\": \"`, "kum quat", `\"}`},
		{`{"password": "`, "kum quat; da", `"}`},
		{`{"password": "`, `ku\"mquat`, `"}`},
		{`{"token": "`, "abcdef", `"}`},
		{"password: '", "a, b; c", "' then"},
		{"password: `", "kum quat", "` then"},
		{"password: ", "ku(mq)[ua]{t}", " ok"},
		{"password: ", "$ecret", " ok"},
		{"password: ", "<kum9uat", " ok"},
		{"password: ", "ab;cd,ef", ", then"},
		{"password=", "p{x", " ok"},
		{"postgres://", "u:p@ss", "@db.example.test/app"},
		{"redis://", ":kumquat", "@cache.example.test"},
		{"mysql --password ", word, " shop"},
		{"run --token ", "abcdef", " now"},
		{"run --db-password=", word, " now"},
		{"sshpass -p ", word, " ssh x"},
		{"curl -u ", "ada:kumquat", " https://example.test"},
		{"curl -s --user '", "ada:kum quat", "' https://example.test"},
		{"<password>", word, "</password>"},
		{`<db-password type="x">`, "kum quat", "</db-password>"},
		{"| password | ", word, " |"},
		{"| **Password** | ", "`kum9uat`", " |"},
		{"**Password:** ", word, " ok"},
		{"**Password**: ", word, " ok"},
		{"_senha_: ", word, " ok"},
		{"the password for staging is ", word, ", ok"},
		{"a senha do banco de teste é ", word, " ok"},
		{"the password is: ", word, " ok"},
		{"Password:\n", word, "\nthen"},
		{"Password:\n  ", word, ""},
		{`{"name":"DB_PASSWORD","value":"`, word, `"}`},
		{"- name: DB_PASSWORD\n  value: ", word, "\n"},
		{"the password was reset to ", word, ", ok"},
		{"the password is set to ", word, " ok"},
		{"the password is now ", word, " ok"},
		{"the password was changed to ", word, " ok"},
		{"the password has been changed to ", word, " ok"},
		{"the password changed to ", word, " ok"},
		{"a senha mudou para ", word, " ok"},
		{"I changed the password to ", word, " ok"},
		{"troquei a senha para ", word, " ok"},
		{"the new password will be ", word, " ok"},
		{"a senha agora é ", word, " ok"},
		{"password (prod): ", word, " ok"},
		{"senha do banco: ", word, " ok"},
		{"password for staging = ", word, " ok"},
		{"", "Authorization: Token abcd-efgh", " ok"},
		{"docker login -u ada -p ", word, " registry.example.test"},
		{"mysql -u ada -p", word, " shop"},
		{"machine example.test login ada password ", word, "\n"},
		{"machine example.test\n  login ada\n  password ", word, "\n"},
		{"password: >-\n  ", "kum quat", "\nuser: ada"},
		{"password: |\n  ", word, "\n"},
		{"enter ", "482913", " there"},
		{"Digite ", "4829", " ali"},
		{"the code is ", "482 913", " now"},
		{"code: ", "482-913", " now"},
		{"use ", "wdjb-mjht", " there"},
		{"use ", "WDAB-MEHT", " there"},
		{"use ", "k7p2-9qxm", " there"},
	} {
		got := redact.Conversation(c.before + c.secret + c.after)
		if want := c.before + redact.Mark + c.after; got != want {
			t.Errorf("Conversation(%q)\n got %q\nwant %q", c.before+c.secret+c.after, got, want)
		}
	}
}

// What answers a request for a secret is one, however ordinary it looks; what
// answers a question about secrets is a decision.
func TestSecretsByWhatTheyAnswer(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ question, answer, want string }{
		{"What is the database password?", "correct horse battery staple", redact.Mark},
		{"Senha", "cavalo certo", redact.Mark},
		{"Paste the code from the browser", "wxyz", redact.Mark},
		{"Qual é a senha do banco?", "cavalo", redact.Mark},
		{"API key", "abcdefgh", redact.Mark},
		{"Enter the password", "no", "no"},
		{"Where should the password live?", "In the keychain", "In the keychain"},
		{"Which key store?", "Keychain", "Keychain"},
		{"Should we rotate the token?", "Yes, tomorrow", "Yes, tomorrow"},
		{"Which database?", "PostgreSQL", "PostgreSQL"},
		{"What is the token?", "abcdefgh", redact.Mark},
		{"What is the token lifetime we want?", "15 minutes, then refresh", "15 minutes, then refresh"},
		{"What is the token we should use here?", "the one Accounts gives us", "the one Accounts gives us"},
		{"What is the secret store for production?", "Vault", "Vault"},
		{"Token storage", "Keychain first, file fallback", "Keychain first, file fallback"},
		{"What is the password policy?", "twelve letters or more", "twelve letters or more"},
		{"What is the API token?", "it's k3yz9ab", "it's " + redact.Mark},
		{"What is the code?", "it's 482913.", "it's " + redact.Mark + "."},
		{"Qual é o código?", "é 482913", "é " + redact.Mark},
		{"Tell me the access key", "use k3yz9ab please", "use " + redact.Mark + " please"},
		{"Enter the credential store password", "swordfish", redact.Mark},
		{"What is the password manager master password?", "swordfish", redact.Mark},
		{"What is the secret recovery phrase?", "kum quat ledger", redact.Mark},
		{"Paste the recovery token", "kum quat ledger", redact.Mark},
	} {
		if got := redact.Answer(c.question, c.answer); got != c.want {
			t.Errorf("Answer(%q, %q) = %q", c.question, c.answer, got)
		}
	}

	for _, c := range []struct{ asked, reply, want string }{
		{"I can't reach the database. What is the password?", "kumquat ledger", redact.Mark},
		{"The page wants a code. Paste the code here:", "wxyz", redact.Mark},
		{"Please send me the token", "ok, later", "ok, later"},
		{"Should I store the token in the keychain?", "the keychain", "the keychain"},
		{"What is the password? Done otherwise.", "keep the blue one", "keep the blue one"},
		{"What is the token lifetime?", "15 minutes", "15 minutes"},
		{"What is the token?", "the old one", "the old one"},
		{"Send me the code from the email.", "here: 482913", "here: " + redact.Mark},
		{"What is the token?", "abcdefgh", redact.Mark},
		{"What is the password?", "one moment", "one moment"},
		{"Me passa a senha?", "um momento", "um momento"}, //nolint:misspell // Portuguese.
		{"What is the password?", "I would rather not paste it here, read it from the file", "I would rather not paste it here, read it from the file"},
	} {
		if got, _ := redact.Reply(c.asked, c.reply); got != c.want {
			t.Errorf("Reply(%q, %q) = %q", c.asked, c.reply, got)
		}
	}

	if got := redact.After("see the log, the password is", "kumquat"); got != redact.Mark {
		t.Errorf("a paste after its name = %q", got)
	}

	if got := redact.After("see this", "kumquat"); got != "kumquat" {
		t.Errorf("another paste = %q", got)
	}
}

// A sign-in link carries its secrets in parameters with names of their own.
func TestConversationMasksLinkParameters(t *testing.T) {
	t.Parallel()

	got := redact.Conversation("open https://app.example.test/cb?state=quat7&next=/home&sig=um3#session=kum9 now")
	if want := "open https://app.example.test/cb?state=<redacted>&next=/home&sig=<redacted>#session=<redacted> now"; got != want {
		t.Errorf("Conversation = %q; want %q", got, want)
	}
}

// A message that is nothing but a code is masked whole.
func TestCodesOnTheirOwn(t *testing.T) {
	t.Parallel()

	for _, message := range []string{"482913", " WDJB-MJHT\n", "x7k2p9", "1234-5678"} {
		if got := redact.Conversation(message); got != redact.Mark {
			t.Errorf("Conversation(%q) = %q", message, got)
		}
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
		"All tests pass: 12 of 12, the compass: north, bypass is on",
		"The password reset flow is broken and the password field to the left is empty",
		"The token to use depends; a token -> refresh token exchange; the --token flag is optional",
		"The password was changed. The password is set in the console and was reset by Ada; it is updated every week",
		"the password has three parts, and a senha foi trocada",
		"password (optional): string, docker run -p 8080:80, hep login, mysql -p shop",
		"password: ${DB_PASSWORD}, token: $TOKEN, secret: <your secret>, key = $(cat file)",
		"| Password | Role |\n|---|---|",
		"end-to-end, up-to-date, long-term, well-known, day-to-day, sha1-hash, READ-ONLY, REAL-TIME",
		"",
	} {
		if got := redact.Conversation(text); got != text {
			t.Errorf("Conversation changed ordinary text:\n got %q\nwant %q", got, text)
		}
	}
}

// hep install's diffs show a person what changes in their configuration: only
// the credentials go.
func TestCredentialsKeepConfigurationReadable(t *testing.T) {
	t.Parallel()

	//nolint:gosec // G101: invented values.
	for text, want := range map[string]string{
		"apiKey: $HEP_BRAIN_API_KEY":               "apiKey: $HEP_BRAIN_API_KEY",
		"http://localhost:4873/@scope/package":     "http://localhost:4873/@scope/package",
		"password: string, token: keep":            "password: string, token: keep",
		"https://ada:kum@quat@api.example.test/v1": "https://" + redact.Mark + "@api.example.test/v1",
		"https://api.example.test:8443/v1":         "https://api.example.test:8443/v1",
	} {
		if got := redact.Credentials(text); got != want {
			t.Errorf("Credentials(%q) = %q; want %q", text, got, want)
		}
	}
}
