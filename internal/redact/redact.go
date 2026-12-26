// Package redact takes credentials out of text hep shows or keeps. It is the
// one list of what a credential looks like.
package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Mark replaces a credential.
const Mark = "<redacted>"

var (
	// literal is a credential written out: a bearer or basic header, a JSON Web
	// Token, or a key with a well-known prefix.
	literal = regexp.MustCompile(
		`(?i:\bbearer\s+[A-Za-z0-9._~+/=-]{8,}|\bauthorization["']?\s*[:=]\s*["']?basic\s+[A-Za-z0-9+/=]{8,})|` +
			`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]*)*|` +
			`\b(?:hep_|hep-v1-|sk-|sk_|rk_|whsec_|gh[oprsu]_|github_pat_|gl(?:pat|dt|rt|cbt|ptt|ft|imt|agent|oas|soat|ffct)-|xox[a-z]-|xapp-|AKIA|ASIA|AIza|ya29\.|` +
			`npm_|pypi-|hf_|SG\.|do[op]_v1_|shp[a-z]{2}_|lin_api_|ntn_|gsk_|xai-|r8_|tvly-|AGE-SECRET-KEY-)[A-Za-z0-9._\-]{7,}[A-Za-z0-9_\-]|` +
			// Google's sign-in codes and refresh tokens, Telegram's and Coolify's tokens.
			`\b[14]/[/01][A-Za-z0-9_-]{20,}|\b[0-9]{8,10}:[A-Za-z0-9_-]{35}\b|\b[0-9]+\|[A-Za-z0-9]{40,}`,
	)
	// userinfo is the credentials part of a URL.
	userinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@]+@`)
	// loosePassword is a URL's password with characters it should have escaped.
	loosePassword = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@:]+:[^\s@"'<>]+@`)
	// privateKey is a PEM or PGP private key, to its end or the text's.
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?` +
		`(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`)
	// parameter is a URL's query or fragment parameter that carries a secret.
	parameter = regexp.MustCompile(`(?i)([?&#;][a-z0-9_.-]*(?:token|code|key|secret|passw|pwd|sig|signature|auth|` +
		`assertion|ticket|session|state|nonce)[a-z0-9_-]*=)[^&#\s"'<>)\]]+`)
	// named is a value given a secret's name: password: x, API_KEY="x", senha é x.
	named = regexp.MustCompile("(?i)([a-z0-9_.-]*(password|passwd|passphrase|passcode|pwd|senha|segredo|secret|token|" +
		"api[_ -]?key|access[_ -]?key|private[_ -]?key|signing[_ -]?key|encryption[_ -]?key|chave|credential|cookie)" +
		"[a-z0-9_-]*[\"'`*]*(?:[ \t]*(?::=|=>|->|=|:)[ \t]*|[ \t]+(?:is|was|to|é|eh|era)[ \t]+)[\"'`*]*)([^\\s\"'`,;]+)")
	// coded is a one-time code after its name.
	coded = regexp.MustCompile(
		"(?i)(\\b(?:code|c[óo]digo|otp|pin|2fa|mfa|totp)\\b[\"'`*]*[ \t]*(?:(?::|=|->|is|é|eh)[ \t]*)?" +
			"[\"'`*]*)([a-z0-9]{4,10}(?:-[a-z0-9]{2,10})*)\\b",
	)
	// grouped is a code in groups, as sign-in, device and recovery codes are.
	grouped = regexp.MustCompile(`\b[A-Z0-9]{4,5}(?:-[A-Z0-9]{4,5})+\b`)
	// long is a run of characters keys are made of, apart from the slash, which
	// paths have too; base64 is one with slashes.
	long   = regexp.MustCompile(`[A-Za-z0-9_+-]{24,}={0,2}`)
	base64 = regexp.MustCompile(`[A-Za-z0-9+/]{32,}={0,2}`)
)

// Credentials replaces the credentials in s that are recognizable on their
// own: known kinds of key and token, private keys and a URL's user and password.
func Credentials(s string) string {
	s = privateKey.ReplaceAllString(s, Mark)
	s = userinfo.ReplaceAllString(s, "${1}"+Mark+"@")

	return literal.ReplaceAllString(s, Mark)
}

// Conversation replaces the credentials in what people and assistants write:
// Credentials, values given a secret's name, sign-in codes, and long random
// strings. It rather takes a harmless word than leave a secret.
func Conversation(s string) string {
	if trimmed := strings.TrimSpace(s); len(trimmed) >= 6 && alone(trimmed) {
		return Mark
	}

	s = Credentials(s)
	s = loosePassword.ReplaceAllString(s, "${1}"+Mark+"@")
	s = parameter.ReplaceAllString(s, "${1}"+Mark)
	s = replaceLast(named, s, func(m []string) bool { return secretValue(m[1], m[2], m[3]) })
	s = replaceLast(coded, s, func(m []string) bool { return strings.ContainsAny(m[2], "0123456789") || upper(m[2]) })
	s = replaceLast(grouped, s, func(m []string) bool { return randomGroups(m[0]) })

	s = replaceLast(base64, s, func(m []string) bool {
		digits, letters := count(m[0])

		return digits > 0 && letters > 0 && 16*strings.Count(m[0], "/") <= len(m[0]) &&
			strings.ToLower(m[0]) != m[0] && strings.ToUpper(m[0]) != m[0] && random(m[0])
	})

	return replaceLast(long, s, func(m []string) bool { return random(m[0]) })
}

// Answer is Conversation for the answer to a form's question: one word given
// to a question about a password, a key or a code is that secret.
func Answer(question, answer string) string {
	if !strings.ContainsAny(strings.TrimSpace(answer), " \t\n") && asksForSecret.MatchString(question) &&
		utf8.RuneCountInString(answer) >= 4 {
		return Mark
	}

	return Conversation(answer)
}

var asksForSecret = regexp.MustCompile(
	`(?i)password|passphrase|passcode|senha|\bpaste\b|\bcole\b|\b(?:secret|segredo|token|` +
		`code|c[óo]digo|otp|pin|2fa)\b|(?:api|access|private|secret)[ _-]?key|chave`,
)

// replaceLast puts Mark in place of the last group of each match of pattern
// (the whole match when it has none) that is a secret.
func replaceLast(pattern *regexp.Regexp, s string, secret func(groups []string) bool) string {
	var (
		b    strings.Builder
		done int
	)

	for _, at := range pattern.FindAllStringSubmatchIndex(s, -1) {
		groups := make([]string, 0, len(at)/2)
		for i := 0; i < len(at); i += 2 {
			groups = append(groups, s[at[i]:at[i+1]])
		}

		if secret(groups) {
			from, to := at[len(at)-2], at[len(at)-1]
			b.WriteString(s[done:from])
			b.WriteString(Mark)

			done = to
		}
	}

	if done == 0 {
		return s
	}

	return b.String() + s[done:]
}

// ordinary are words that follow "password is" or "token:" in plain sentences
// and code, where masking them would only hurt.
var ordinary = strings.Fields(`a an the not no never none null nil true false string str bool int number bytes any
	undefined required optional missing invalid valid expired wrong empty unset stored kept saved shown hidden set
	sent read only always still also now gone lost correct incorrect needed used reused rotated revoked encrypted
	redacted masked plain what how why when where which who this that these those in on at for from by with without
	your my our their its be being been masked. be, o os um uma não nao nunca que para com sem errada certa obrigatória`)

// secretValue reports whether value, which follows the name of a kind of
// secret (all of what led to it is before), is one and not a word of the
// sentence, a type or a reference to where it is kept.
func secretValue(before, kind, value string) bool {
	word := strings.ToLower(strings.TrimRight(value, ".)!?*:"))
	if len(word) < 4 || strings.HasPrefix(value, "<") || strings.HasPrefix(value, "$") ||
		strings.ContainsAny(value, "({[") || slices.Contains(ordinary, word) {
		return false
	}

	switch strings.ToLower(kind) {
	case "password", "passwd", "passphrase", "passcode", "pwd", "senha":
		// "The password to staging" names no password; "to hunter2" does.
		return !strings.HasSuffix(strings.TrimRight(before, " \t"), " to") || strings.ContainsAny(word, "0123456789")
	}

	if strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~") || strings.HasPrefix(value, ".") {
		return false // the file it is in
	}

	// A token or a key is random; what follows in a sentence is a word.
	return strings.ContainsAny(word, "0123456789") && len(word) >= 8 || len(word) >= 20
}

func upper(s string) bool { return strings.ToUpper(s) == s }

// alone reports whether a whole message is one code: digits with or without
// letters, or groups of them.
func alone(s string) bool {
	digits, letters := count(s)

	return digits > 0 && (digits+letters == len(s) || grouped.FindString(s) == s) ||
		grouped.FindString(s) == s && randomGroups(s)
}

func count(s string) (digits, letters int) {
	for _, c := range []byte(s) {
		switch class(c) {
		case digit:
			digits++
		case lower, capital:
			letters++
		}
	}

	return digits, letters
}

// randomGroups reports whether AAAA-9999 is a code and not two words or numbers.
func randomGroups(s string) bool {
	digits, letters := count(s)

	return digits > 0 && letters > 0 || digits == 0 && !strings.ContainsAny(s, "AEIOU")
}

const (
	other = iota
	digit
	lower
	capital
)

func class(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return digit
	case c >= 'a' && c <= 'z':
		return lower
	case c >= 'A' && c <= 'Z':
		return capital
	default:
		return other
	}
}

// random reports whether s changes between small letters, capitals and digits
// as often as a key does; names, paths and sentences in code change less.
func random(s string) bool {
	var (
		seen    [4]bool
		changes int
		hex     = true
	)

	last := other

	for _, c := range []byte(s) {
		now := class(c)
		if now == other {
			hex = hex && (c == '-' || c == '=')

			continue
		}

		if now != last && last != other {
			changes++
		}

		last, seen[now] = now, true
		hex = hex && (now == digit || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F')
	}

	switch {
	case !seen[digit]:
		return false
	case hex:
		// Commits and UUIDs are not secrets; longer ones can be keys.
		return len(s) >= 48
	case seen[lower] && seen[capital]:
		return changes*10 >= 3*len(s)
	default:
		return len(s) >= 32 && changes*100 >= 35*len(s)
	}
}
