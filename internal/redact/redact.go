// Package redact takes credentials out of text hep shows or keeps. It is the
// one list of what a credential looks like.
package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mark replaces a credential.
const Mark = "<redacted>"

// Names of secrets, for the patterns below. The short ones count only as a word
// or a word's last part: DB_PASS, not compass.
const (
	passwords  = `password|passwd|passphrase|passcode|passwort|senha|(?:recovery|seed)[ _-](?:phrase|words)|mnemonic`
	keys       = `segredo|secret|token|api[_ -]?key|access[_ -]?key|private[_ -]?key|signing[_ -]?key|encryption[_ -]?key|chave|credential|cookie`
	shortNames = `pass|pw|pwd|psw`
	// name is a secret's name with what is around it: DB_PASSWORD, apiToken2.
	name = `(?:[a-z0-9_.-]*(?:` + passwords + `|` + keys + `)[a-z0-9_-]*|\b(?:[a-z0-9]+[_.-])*(?:` + shortNames + `)\b)`
	// marks are quotes and emphasis around a name or before a value.
	marks = "[\"'`*_\\\\]*"
	// where says which of several secrets it is: (prod), for staging, do banco.
	where = `(?:[ \t]*\([^()\n]{1,40}\)|[ \t]+(?:for|of|on|in|para|do|da|de|no|na)(?:[ \t]+[^\s.:;,]+){1,5}?)?`
	// became is what can stand between "is" and the value: is now, was reset to.
	became = `(?:[ \t]+(?:now|currently|still|again|been|set|reset|changed|updated|rotated|to|as|agora|para|alterada|alterado|` +
		`trocada|trocado|mudada|mudado|redefinida|definida)\b)*`
)

var (
	// literal is a credential written out: a bearer or basic header, a JSON Web
	// Token, or a key with a well-known prefix.
	literal = regexp.MustCompile(
		`(?i:\bbearer\s+[A-Za-z0-9._~+/=-]{8,}|\bauthorization["']?\s*[:=]\s*["']?(?:basic|token|apikey|digest)\s+[A-Za-z0-9._~+/=-]{8,})|` +
			`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]*)*|` +
			`\b(?:hep_|hep-v1-|sk-|sk_|rk_|whsec_|gh[oprsu]_|github_pat_|gl(?:pat|dt|rt|cbt|ptt|ft|imt|agent|oas|soat|ffct)-|` +
			`xox[a-z]-|xapp-|AKIA|ASIA|AIza|ya29\.|npm_|pypi-|hf_|SG\.|do[op]_v1_|shp[a-z]{2}_|lin_api_|ntn_|gsk_|xai-|r8_|tvly-|` +
			`AGE-SECRET-KEY-)[A-Za-z0-9._\-]{7,}[A-Za-z0-9_\-]|` +
			// Google's sign-in codes and refresh tokens, Telegram's and Coolify's tokens.
			`\b[14]/[/01][A-Za-z0-9_-]{20,}|\b[0-9]{8,10}:[A-Za-z0-9_-]{35}\b|\b[0-9]+\|[A-Za-z0-9]{40,}`,
	)
	// userinfo is the credentials part of a URL, up to the last @ of its host,
	// for a password that has one itself.
	userinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)(?:[^/\s@:"'<>]*:[^/\s"'<>]+|[^/\s@"'<>]+)@`)
	// looseUserinfo has more characters a URL's password should have escaped.
	looseUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@:]*:[^\s"'<>]+@`)
	// privateKey is a PEM or PGP private key, to its end or the text's.
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?` +
		`(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|\z)`)
	// parameter is a URL's query or fragment parameter that carries a secret.
	parameter = regexp.MustCompile(`(?i)([?&#;][a-z0-9_.-]*(?:token|code|key|secret|passw|pwd|sig|signature|auth|` +
		`assertion|ticket|session|state|nonce)[a-z0-9_-]*=)([^&#\s"'<>)\]]+)`)

	// What leads to a secret's value, which value takes from there.

	// assigned: password: x, API_KEY="x", "password": "x", **Password:** x.
	assigned = regexp.MustCompile(`(?i)(` + name + `)` + marks + where + `[ \t]*(?::=|=>|->|=|:)[ \t]*[*_]*[ \t]*`)
	// stated: the password is x, the password for staging was reset to x, a senha é x.
	stated = regexp.MustCompile(
		`(?i)(` + name + `)` + marks + where + `[ \t]+(is|was|has[ \t]+been|will[ \t]+be|agora[ \t]+é|to|(?:has[ \t]+)?(?:set|reset|changed|updated|rotated)[ \t]+to|` +
			`é|eh|era|foi|mudou|ficou|virou)` + became + `[ \t]*:?[ \t]+`,
	)
	// changed: I changed the password to x, troquei a senha para x.
	changed = regexp.MustCompile(
		`(?i)\b(?:changed?|set|reset|updated?|rotated?|mudei|troquei|alterei|redefini)[ \t]+(?:[a-z]+[ \t]+){0,3}?(` + name + `)` +
			marks + where + `[ \t]+(?:to|para)[ \t]*:?[ \t]+`,
	)
	// below: "Password:" with the value alone on the next line.
	below = regexp.MustCompile(`(?im)(` + name + `)` + marks + `[ \t]*:[ \t]*[*_]*[ \t]*\r?\n[ \t]*(\S+)[ \t]*$`)
	// block: password: >- with the value on the next line.
	block = regexp.MustCompile(`(?im)(` + name + `)` + marks + `[ \t]*:[ \t]*[|>][-+0-9]*[ \t]*\r?\n[ \t]*([^\r\n]+)`)
	// netrc is a password in a .netrc file, on a line of its own or with the rest.
	netrc = regexp.MustCompile(
		`(?m)(?:^[ \t]*password|\b(?:machine\s+\S+|default)\s+login\s+\S+\s+password)[ \t]+(\S+)[ \t]*$`,
	)
	// short is a password after -p: docker login -p x, mysql -px.
	short = regexp.MustCompile(
		`(?i)(?:\blogin\b[^\n|;&,]*?[ \t]-p[ \t=]+|\b(?:mysql|mysqldump|mysqladmin|mariadb)\b[^\n|;&]*?[ \t]-p)`,
	)
	// flagged: --password x, --token x, sshpass -p x.
	flagged = regexp.MustCompile(
		`(?i)(?:\s|^)(--?(?:[a-z0-9]+-)*(?:` + passwords + `|` + keys + `|` + shortNames + `)|sshpass[ \t]+-p)[ \t]+`,
	)
	// curl is curl's user and password.
	curl = regexp.MustCompile(`(?i)\bcurl\b[^\n]*?\s(?:-u|--user)(?:[ \t]+|=)?`)
	// element: <password>x</password>.
	element = regexp.MustCompile(`(?i)<` + name + `(?:\s[^<>]*)?>\s*([^<]+)`)
	// cell: | password | x |.
	cell = regexp.MustCompile(`(?i)\|[ \t]*` + marks + `(` + name + `)` + marks + `[ \t]*\|[ \t]*([^|\n]+)`)
	// paired: {"name": "DB_PASSWORD", "value": "x"}, and the same in YAML.
	paired = regexp.MustCompile(
		`(?i)\b(?:name|key)\\?["']?[ \t]*[:=][ \t]*\\?["']?(` + name + `)\\?["']?\s*,?\s*\\?["']?value\\?["']?[ \t]*[:=][ \t]*`,
	)

	// coded is a one-time code after its name, and entered one after the verb.
	coded = regexp.MustCompile(
		"(?i)\\b(?:code|c[óo]digo|otp|pin|2fa|mfa|totp)\\b" + marks + "[ \t]*(?:(?::|=|->|is|é|eh)[ \t]*)?" + marks +
			"([0-9]{3}[ -][0-9]{3,4}|[a-z0-9]{4,10}(?:-[a-z0-9]{2,10})*)\\b",
	)
	entered = regexp.MustCompile(
		"(?i)\\b(?:enter|type|digite|insira|informe)\\b[ \t]+(?:(?:the|this|o)[ \t]+)?(?:(?:code|c[óo]digo)[ \t]+)?" + marks +
			`([0-9]{3}[ -][0-9]{3,4}|[0-9]{4,8}|[a-z0-9]{4,5}(?:-[a-z0-9]{4,5})+)\b`,
	)
	// chain is words or codes joined by hyphens.
	chain = regexp.MustCompile(`[A-Za-z0-9]+(?:-[A-Za-z0-9]+)+`)
	// long is a run of characters keys are made of, apart from the slash, which
	// paths have too; base64 is one with slashes.
	long   = regexp.MustCompile(`[A-Za-z0-9_+-]{24,}={0,2}`)
	base64 = regexp.MustCompile(`[A-Za-z0-9+/]{32,}={0,2}`)

	isPassword = regexp.MustCompile(`(?i)` + passwords + `|(?:^|[^a-z])(?:` + shortNames + `)$`)
	// constant is a name as environment variables have it.
	constant = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
	// reference is where a secret is kept, not the secret.
	reference = regexp.MustCompile(
		`^(?:\$\{|\$\(|\{\{|\$[A-Z_][A-Z0-9_]*$|<[A-Za-z][A-Za-z _-]*>$|(?:process\.env|os\.|env\.|import\.meta))`,
	)
)

// Credentials replaces the credentials in s that are recognizable on their
// own: known kinds of key and token, private keys and a URL's user and password.
func Credentials(s string) string {
	s = privateKey.ReplaceAllString(s, Mark)
	s = userinfo.ReplaceAllString(s, "${1}"+Mark+"@")

	return literal.ReplaceAllString(s, Mark)
}

// Conversation replaces the credentials in what people and assistants write:
// Credentials, values with a secret's name next to them, sign-in codes, and
// long random strings. It rather takes a harmless word than leave a secret. A
// short random string that nothing names stays.
func Conversation(s string) string {
	if trimmed := strings.TrimSpace(s); len(trimmed) >= 6 && alone(trimmed) {
		return Mark
	}

	s = looseUserinfo.ReplaceAllString(s, "${1}"+Mark+"@")
	s = Credentials(s)
	s = replaceLast(parameter, s, func([]string) bool { return true })

	s = replaceValue(paired, s, func(lead []string, v string, _ bool) bool { return !harmless(v) })
	s = replaceValue(
		assigned,
		s,
		func(lead []string, v string, quoted bool) bool { return secretValue(lead[1], v, quoted, lead[0]) },
	)
	s = replaceValue(stated, s, func(lead []string, v string, quoted bool) bool {
		// "The password to staging" names no password; "to hunter2" does.
		return secretValue(lead[1], v, quoted, "") && (!strings.EqualFold(lead[2], "to") || quoted || !letters(v))
	})
	s = replaceValue(changed, s, func(lead []string, v string, quoted bool) bool {
		return secretValue(lead[1], v, quoted, "")
	})
	s = replaceValue(flagged, s, func(lead []string, v string, quoted bool) bool {
		return !strings.HasPrefix(v, "-") && !harmless(v) && (quoted || isPassword.MatchString(lead[1]) || len(v) >= 6)
	})
	s = replaceValue(
		curl,
		s,
		func(_ []string, v string, _ bool) bool { return strings.Contains(v, ":") && !harmless(v) },
	)
	s = replaceValue(short, s, func(_ []string, v string, _ bool) bool { return !harmless(v) })
	s = replaceLast(netrc, s, func(m []string) bool { return !harmless(m[1]) })
	s = replaceLast(block, s, func(m []string) bool { return secretValue(m[1], m[2], false, "") })
	s = replaceLast(below, s, func(m []string) bool { return secretValue(m[1], m[2], false, "") })
	s = replaceLast(element, s, func(m []string) bool { return !harmless(strings.TrimSpace(m[1])) })
	s = replaceLast(cell, s, func(m []string) bool {
		v := strings.Trim(m[2], " \t`*")

		return !harmless(v) &&
			(isPassword.MatchString(m[1]) && strings.Count(v, " ") < 4 || secretValue(m[1], v, false, ""))
	})

	s = replaceLast(coded, s, func(m []string) bool { return strings.ContainsAny(m[1], "0123456789") || upper(m[1]) })
	s = replaceLast(entered, s, func([]string) bool { return true })
	s = replaceLast(chain, s, func(m []string) bool { return codeGroups(m[0]) })
	s = replaceLast(base64, s, func(m []string) bool {
		digits, letters := count(m[0])

		return digits > 0 && letters > 0 && 16*strings.Count(m[0], "/") <= len(m[0]) &&
			strings.ToLower(m[0]) != m[0] && strings.ToUpper(m[0]) != m[0] && random(m[0])
	})

	return replaceLast(long, s, func(m []string) bool { return random(m[0]) })
}

var (
	secretNamed   = regexp.MustCompile(`(?i)` + passwords + `|\b(?:` + keys + `|code|c[óo]digo|otp|pin|2fa)\b`)
	passwordNamed = regexp.MustCompile(`(?i)` + passwords)
	// entering is a sentence that wants the secret typed or pasted.
	entering = regexp.MustCompile(`(?i)\b(?:paste|enter|type|cole|digite|informe|insira)\b`)
	// asking is a sentence that wants the secret itself, not an opinion on it.
	asking = regexp.MustCompile(
		`(?i)\b(?:paste|enter|type|send|give|tell|share|provide|cole|digite|informe|insira|mande|envie|passe|` +
			`what(?:'s| is| are)|me (?:diga|passa|manda))\b|\bqual (?:é|e|o|a)\s`,
	)
	// deciding is a question about a secret whose answer is a decision.
	deciding = regexp.MustCompile(
		`(?i)\b(?:should|shall|where|which|how|when|who|do|does|can|could|may|onde|como|quando|devo|devemos|quem|posso)\b`,
	)
	// about is something of a secret's that is none: its lifetime, its store.
	about = regexp.MustCompile(
		`(?i)(?:` + passwords + `|\b(?:` + keys + `|code))s?[ \t_-]+(?:lifetime|life|ttl|expiry|expiration|` +
			`duration|age|length|size|format|prefix|name|type|kind|scopes?|audience|store|storage|stores|manager|vault|location|` +
			`policy|policies|rules?|rotation|reset|refresh|exchange|flow|field|label|budget|limits?|count|usage|costs?|review|` +
			`style|owner|base|path|quality|coverage|handling|strategy|provider)\b`,
	)
)

// aside reports whether question is about something of a secret's, and names no
// password besides: "the credential store password" is one.
func aside(question string) bool {
	rest := about.ReplaceAllString(question, " ")

	return rest != question && !passwordNamed.MatchString(rest)
}

// asks reports whether question wants a secret for an answer: it says so, or it
// is no more than the secret's name, as a form's label is.
func asks(question string) bool {
	return secretNamed.MatchString(question) && !aside(question) &&
		(asking.MatchString(question) || len(strings.Fields(question)) <= 5 && !deciding.MatchString(question))
}

// whole reports whether all of an answer to asked, which wants a secret, is the
// secret. Of several words only a password is, or what was to be entered: a
// token, a key and a code are one word, and more words are about them.
func whole(asked, answer string) bool {
	return len(strings.Fields(answer)) == 1 || passwordNamed.MatchString(asked) || entering.MatchString(asked)
}

// Answer is Conversation for the answer to a form's question, which can be the
// secret the question asks for, however ordinary it looks.
func Answer(question, answer string) string {
	if strings.TrimSpace(answer) != "" && !consent(answer) && asks(question) {
		if whole(question, answer) {
			return Mark
		}

		answer = codes(answer)
	}

	return After(question, answer)
}

// After is Conversation for a text that follows before, such as what was
// pasted after "the password is": one word there is the secret.
func After(before, text string) string {
	last := lastSentence(before)
	if word := strings.TrimSpace(text); secretNamed.MatchString(last) && !strings.ContainsAny(word, " \t\n") &&
		utf8.RuneCountInString(
			word,
		) >= 3 && !harmless(word) && !deciding.MatchString(last) && !aside(last) {
		return Mark
	}

	return Conversation(text)
}

var word = regexp.MustCompile(`[^\s"'` + "`" + `*,;:()]+`)

// codes masks the words of a short answer that can be the token or the code it
// was asked for, as in "it's 482913".
func codes(answer string) string {
	if len(strings.Fields(answer)) > 2*replyWords {
		return answer
	}

	return word.ReplaceAllStringFunc(answer, func(w string) string {
		if v := strings.TrimRight(w, ".!?"); len(v) >= 6 && strings.ContainsAny(v, "0123456789") {
			return Mark + w[len(v):]
		}

		return w
	})
}

// replyWords is how long a reply can be and still be only a password.
const replyWords = 6

// Reply masks a short text, already masked by Conversation, that answers an
// assistant who asked for a secret. It is waiting when the text only agrees or
// puts off, and the secret can still come.
func Reply(asked, text string) (masked string, waiting bool) {
	last := lastSentence(asked)
	if strings.TrimSpace(text) == "" || !asking.MatchString(last) || !asks(last) {
		return text, false
	}

	if consent(text) {
		return text, true
	}

	if len(strings.Fields(text)) <= replyWords && whole(last, text) {
		return Mark, false
	}

	return codes(text), false
}

var sentenceEnd = regexp.MustCompile(`[.!?…:]\s+|\n+`)

// lastSentence is the last sentence of text with letters in it.
func lastSentence(text string) string {
	parts := sentenceEnd.Split(strings.TrimSpace(text), -1)
	for _, part := range slices.Backward(parts) {
		if strings.ContainsFunc(part, unicode.IsLetter) {
			return part
		}
	}

	return ""
}

// consent reports whether a reply only agrees, refuses or puts off.
func consent(reply string) bool {
	return !strings.ContainsAny(reply, "0123456789") && !slices.ContainsFunc(
		strings.FieldsFunc(strings.ToLower(reply), func(r rune) bool { return !unicode.IsLetter(r) && r != '\'' }),
		func(word string) bool { return !slices.Contains(agreeing, word) },
	)
}

//nolint:misspell // Portuguese words too.
var agreeing = strings.Fields(
	`yes no ok okay sure fine done later skip not now yet go ahead please thanks i do don't it won't will you
	one a moment minute second sec let me check hold on wait here it is
	sim não nao pode claro depois feito pronto agora ainda obrigado um momento minuto segundo espera já ja vou ver
	cancel stop never mind`,
)

// replaceLast puts Mark in place of the last group of each match of pattern
// (the whole match when it has none) that is a secret.
func replaceLast(pattern *regexp.Regexp, s string, secret func(groups []string) bool) string {
	var (
		b    strings.Builder
		done int
	)

	for _, at := range pattern.FindAllStringSubmatchIndex(s, -1) {
		if secret(groups(s, at)) {
			from, to := at[len(at)-2], at[len(at)-1]
			to = from + len(strings.TrimRight(s[from:to], " \t\r\n"))
			b.WriteString(s[done:from])
			b.WriteString(Mark)

			done = to
		}
	}

	return b.String() + s[done:]
}

func groups(s string, at []int) []string {
	found := make([]string, 0, len(at)/2)

	for i := 0; i < len(at); i += 2 {
		if at[i] < 0 {
			found = append(found, "")
		} else {
			found = append(found, s[at[i]:at[i+1]])
		}
	}

	return found
}

// replaceValue puts Mark in place of the value after each match of lead that is
// a secret. A value in quotes goes to their end, any other to the next space.
func replaceValue(lead *regexp.Regexp, s string, secret func(lead []string, value string, quoted bool) bool) string {
	var (
		b    strings.Builder
		done int
	)

	for at := 0; at < len(s); {
		found := lead.FindStringSubmatchIndex(s[at:])
		if found == nil {
			break
		}

		for i := range found {
			if found[i] >= 0 {
				found[i] += at
			}
		}

		from, to, quoted := value(s, found[1])
		at = max(found[1], found[0]+1)

		if from < to && secret(groups(s, found), s[from:to], quoted) {
			b.WriteString(s[done:from])
			b.WriteString(Mark)

			done, at = to, max(to, at)
		}
	}

	return b.String() + s[done:]
}

// value is where the value that starts at a place of s begins and ends.
func value(s string, at int) (from, to int, quoted bool) {
	rest := s[at:]
	if line := strings.IndexByte(rest, '\n'); line >= 0 {
		rest = rest[:line]
	}

	// In JSON within a JSON text the quotes are escaped themselves.
	if inner, ok := strings.CutPrefix(rest, `\"`); ok {
		if end := strings.Index(inner, `\"`); end >= 0 {
			return at + 2, at + 2 + end, true
		}
	}

	if rest != "" && strings.ContainsRune("\"'`", rune(rest[0])) {
		for end := 1; end < len(rest); end++ {
			switch rest[end] {
			case '\\':
				end++
			case rest[0]:
				return at + 1, at + end, true
			}
		}

		at, rest = at+1, rest[1:]
	}

	end := strings.IndexAny(rest, " \t\r\n|")
	if end < 0 {
		end = len(rest)
	}

	if tag := strings.Index(rest[:end], "</"); tag >= 0 {
		end = tag
	}

	// What ends the sentence or closes the brackets around it is not the value's.
	word := strings.TrimRight(rest[:end], ".,;:\"'`*")
	for _, pair := range []string{"()", "[]", "{}"} {
		for strings.HasSuffix(word, pair[1:]) && strings.Count(word, pair[:1]) < strings.Count(word, pair[1:]) {
			word = strings.TrimRight(word[:len(word)-1], ".,;:\"'`*")
		}
	}

	return at, at + len(word), false
}

// ordinary are words that follow "password is" or "token:" in plain sentences
// and code, where masking them would only hurt.
var ordinary = strings.Fields(
	`a an the not no never none null nil true false string str bool int number bytes any object array
	undefined required optional missing invalid valid expired wrong empty unset stored kept saved shown hidden set
	sent read only always still also now gone lost correct incorrect needed used reused rotated revoked encrypted
	redacted masked plain what how why when where which who this that these those in on at for from by with without
	your my our their its it be being been and or if of to is was ok yes value description role user name type field
	flag option argument parameter changed reset updated every each daily weekly monthly after before once again
	automatically salva salvo criada usada enviada perdida trocada alterada mudada redefinida
	os um uma não nao nunca que para com sem errada errado certa certo obrigatória ou se`,
)

// harmless reports whether a value is a word of the sentence, a type, or a
// reference to where the secret is kept.
func harmless(v string) bool {
	return v == "" || strings.Contains(v, Mark) || reference.MatchString(v) || strings.Trim(v, "-:.…*") == "" ||
		slices.Contains(ordinary, strings.ToLower(strings.Trim(v, ".,;:!?")))
}

// secretValue reports whether v, given the name of a secret, is one. assignment
// is what set it, when something did.
func secretValue(name, v string, quoted bool, assignment string) bool {
	if harmless(v) {
		return false
	}

	if isPassword.MatchString(name) {
		return utf8.RuneCountInString(v) >= 3 || strings.Contains(assignment, "=")
	}

	if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~") || strings.HasPrefix(v, "./") {
		return false // the file it is in
	}

	switch {
	case constant.MatchString(name) && strings.Contains(assignment, "="), quoted && !strings.ContainsAny(v, " \t\n"):
		return utf8.RuneCountInString(v) >= 4
	default:
		// A token or a key is random; what follows in a sentence is a word.
		return !strings.ContainsAny(v, " \t") && (strings.ContainsAny(v, "0123456789") && len(v) >= 8 || len(v) >= 20)
	}
}

func upper(s string) bool { return strings.ToUpper(s) == s }

func letters(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && r != '-' && r != '\'' })
}

// alone reports whether a whole message is one code: digits with or without
// letters, or groups of them.
func alone(s string) bool {
	digits, letters := count(s)
	if chain.FindString(s) == s && codeGroups(s) {
		return true
	}

	return digits > 0 && (digits+letters == len(s) || numbers.MatchString(s))
}

var numbers = regexp.MustCompile(`^[0-9]{3,5}(?:[ -][0-9]{3,5})+$`)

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

// common are words of four or five letters that capitals join in pairs, which
// are no codes.
var common = strings.Fields(
	`READ ONLY WRITE HTTP HTTPS JSON HTML YAML TEXT FULL HIGH LEVEL OPEN FAIL SAFE FAST REAL TIME LONG TERM ZERO
	MUST HAVE FIRST CLASS LAST BEST CASE EDGE WELL KNOWN HARD SOFT CODE BASE DATA FILE USER ROLE TEST UNIT LIVE TRUE FALSE NEVER WITH
	FROM INTO OVER UNDER BLUE GREEN BLACK WHITE HEAD TAIL SIDE CROSS SELF HOST BUILT MADE HAND WORK FLOW TASK BACK FRONT`,
)

// codeGroups reports whether words joined by hyphens are a sign-in, device or
// recovery code: groups of four or five in one case, with letters and digits
// or letters no word has.
func codeGroups(s string) bool {
	parts := strings.Split(s, "-")

	for _, part := range parts {
		if len(part) != 4 && len(part) != 5 || upper(part) != upper(s) ||
			!upper(part) && strings.ToLower(part) != part {
			return false
		}
	}

	digits, letters := count(s)

	switch {
	case letters == 0:
		return false
	case !upper(s):
		return !strings.ContainsAny(s, "aeiou")
	case digits > 0 || !strings.ContainsAny(s, "AEIOU"):
		return true
	default:
		return len(parts) == 2 && (!slices.Contains(common, parts[0]) || !slices.Contains(common, parts[1]))
	}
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
