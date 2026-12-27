package history

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/redact"
)

// The kinds of turn. A person's message, or their answer to a form, is what
// they said. What they pasted is not their words, and a reply is the assistant's.
const (
	KindMessage = "message"
	KindAnswer  = "answer"
	KindPasted  = "pasted"
	KindReply   = "reply"
	// KindUnproven came in as the person's, but omp doesn't show that they
	// typed it: a script's prompt, the text a command stands for, or a message
	// long enough to hold a paste.
	KindUnproven = "unproven"
)

// statement is one turn as the transcript has it, with its secrets masked.
type statement struct {
	entry string
	part  int
	time  time.Time
	kind  string
	// question is what an answer to a form answers.
	question, text string
}

// transcript is an omp session file. omp's own format is described in its
// docs/session.md: JSON lines, a header of type "session" after an optional
// title line, then entries that omp appends, or rewrites as a whole.
type transcript struct {
	source, path   string
	size, modified int64
}

// header is a session's first record.
type header struct {
	Type        string   `json:"type"`
	ID          string   `json:"id"`
	Directory   string   `json:"cwd"`
	Additional  []string `json:"additionalDirectories"`
	ForkTrigger string   `json:"forkTrigger"`
}

// directories are those the session works in.
func (h *header) directories() []string { return append([]string{h.Directory}, h.Additional...) }

func (h *header) session(source string) Session {
	return Session{ID: h.ID, Directories: h.directories(), Source: source}
}

// transcripts lists the main sessions' files below omp's sessions directory:
// those directly in a project's directory. A session's own directory beside
// its file holds its subagents'.
func transcripts(from Source) ([]transcript, error) {
	sessions := from.Sessions

	projects, err := os.ReadDir(sessions)
	if err != nil {
		return nil, unreadableSessions(err)
	}

	var found []transcript

	for _, project := range projects {
		if !project.IsDir() {
			continue
		}

		files, err := os.ReadDir(filepath.Join(sessions, project.Name()))
		if err != nil {
			return nil, unreadableSessions(err)
		}

		for _, file := range files {
			if !file.Type().IsRegular() || filepath.Ext(file.Name()) != ".jsonl" {
				continue
			}

			info, err := file.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue // deleted meanwhile
			}

			if err != nil {
				return nil, unreadableSessions(err)
			}

			found = append(found, transcript{
				source: from.ID, path: filepath.Join(sessions, project.Name(), file.Name()),
				size: info.Size(), modified: info.ModTime().UnixNano(),
			})
		}
	}

	return found, nil
}

// ErrSessions is omp's sessions directory missing or unreadable. Nothing is
// taken for deleted then.
var ErrSessions = errors.New("omp's sessions can't be read, and nothing was changed")

func unreadableSessions(err error) error {
	return exit.With(exit.Blocked, fmt.Errorf("%w: %w", ErrSessions, err))
}

// Session is a main session omp has, by its header alone.
type Session struct {
	ID          string
	Directories []string
	// Source is the profile it belongs to.
	Source string
}

func (s Session) key() string { return s.Source + "\x00" + s.ID }

// Survey lists the main sessions below omp's sessions directory. It reads no
// message.
func Survey(from Source) ([]Session, error) {
	files, err := transcripts(from)
	if err != nil {
		return nil, err
	}

	found := make([]Session, 0, len(files))

	for _, file := range files {
		// One that can't be read is as unknown as one without a header.
		if h, err := readHeader(file.path); err == nil && h != nil {
			found = append(found, h.session(from.ID))
		}
	}

	return found, nil
}

// archived reports whether omp moved the session of the file path into its
// archive (`omp gc --archive`), which is not a deletion.
func archived(sessions, path string) bool {
	rel, err := filepath.Rel(sessions, path)
	if err != nil {
		return false
	}

	_, err = os.Stat(filepath.Join(filepath.Dir(sessions), "archive", "sessions", rel+".gz"))

	return err == nil
}

// maxHeader bounds how far into a file its header is looked for.
const maxHeader = 1 << 20

// readHeader is the session header of the file path; nil when it has none,
// as a file omp just created, or belongs to a subagent.
func readHeader(path string) (h *header, err error) {
	file, err := os.Open(path) //nolint:gosec // G304: a file of omp's sessions directory.
	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, file.Close()) }()

	lines := bufio.NewReader(io.LimitReader(file, maxHeader))

	defer func() {
		// It read on into the conversation, which can be one that is left out.
		more, _ := lines.Peek(lines.Buffered()) //nolint:errcheck // They are there.
		clear(more)
	}()

	for range 2 { // a title may come first
		line, err := lines.ReadBytes('\n')
		if err != nil {
			return nil, nil // no whole header yet
		}

		var found header
		if sonic.Unmarshal(line, &found) == nil && found.Type == "session" && found.ID != "" {
			if found.ForkTrigger == "task" {
				return nil, nil // a subagent's
			}

			return &found, nil
		}

		clear(line)
	}

	return nil, nil // not a session
}

// record is the part of an entry this package reads.
type record struct {
	Type        string    `json:"type"`
	ID          string    `json:"id"`
	Time        time.Time `json:"timestamp"`
	Message     message   `json:"message"`
	Attribution string    `json:"attribution"`
	CustomType  string    `json:"customType"`
	Details     details   `json:"details"`
}

type message struct {
	Role        string  `json:"role"`
	Attribution string  `json:"attribution"`
	StopReason  string  `json:"stopReason"`
	ToolName    string  `json:"toolName"`
	Content     any     `json:"content"`
	RichText    []any   `json:"richText"`
	Details     details `json:"details"`
}

type details struct {
	// A skill the person ran, with what they typed after it.
	Name         string `json:"name"`
	Arguments    string `json:"args"`
	RichArgument []any  `json:"argsRichText"`
	RichText     []any  `json:"richText"`
	// The answers to a form.
	Answers  []answer `json:"answers"`
	Notes    any      `json:"notes"`
	TimedOut bool     `json:"timedOut"`
}

type answer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

var roleField = regexp.MustCompile(`"message":\{"role":"(\w+)"`)

// sniff is how much of a line tells whether it is worth decoding.
const sniff = 4 << 10

// wanted reports whether the line that begins with start can hold a turn. Most
// of a transcript is tool output and state, in lines of up to megabytes. A line
// it does not recognize is decoded.
func wanted(start []byte) bool {
	start = start[:min(len(start), sniff)]

	kind, ok := bytes.CutPrefix(start, []byte(`{"type":"`))
	if !ok {
		return true
	}

	switch {
	case bytes.HasPrefix(kind, []byte(`message"`)):
		role := roleField.FindSubmatch(start)
		if role == nil || string(role[1]) != "toolResult" {
			return role == nil || string(role[1]) == "user" || string(role[1]) == "assistant"
		}

		return bytes.Contains(start, []byte(`"toolName":"ask"`))
	case bytes.HasPrefix(kind, []byte(`custom_message"`)):
		return bytes.Contains(start, []byte(`"customType":"skill-prompt"`))
	default:
		return false
	}
}

// read passes every turn after the first from bytes of the transcript to each,
// in order, and returns where the last whole line ends and how many lines it
// could not decode. A line without its end is still being written. Once stop
// says so it ends before the next entry with a turn, and whole is false; it
// always gets past one.
func read(
	file io.Reader, from int64, stop func() bool, each func(*statement) error,
) (end int64, damaged int, whole bool, err error) {
	var (
		lines = bufio.NewReaderSize(file, 256<<10)
		line  []byte
	)

	end = from
	some := false

	for {
		line = line[:0]

		part, err := lines.ReadSlice('\n')
		length, keep := len(part), wanted(part)

		for errors.Is(err, bufio.ErrBufferFull) {
			if keep {
				line = append(line, part...)
			}

			part, err = lines.ReadSlice('\n')
			length += len(part)
		}

		if errors.Is(err, io.EOF) {
			return end, damaged, true, nil
		}

		if err != nil {
			return end, damaged, false, err
		}

		start := end
		end += int64(length)

		if !keep {
			continue
		}

		if len(line) > 0 {
			line = append(line, part...)
			part = line
		}

		var entry record
		if sonic.Unmarshal(part, &entry) != nil {
			damaged++

			continue
		}

		said := entry.statements()
		if some && len(said) > 0 && stop() {
			return start, damaged, false, nil
		}

		some = some || len(said) > 0

		for i := range said {
			if err := each(&said[i]); err != nil {
				return end, damaged, false, err
			}
		}
	}
}

// statements are the turns of an entry: only what the person sent themselves
// (omp marks it with attribution "user"; injected text, other agents' messages
// and a guest's have another attribution or type), their answers to a form, and
// the text an assistant ended its work with. A form that timed out was
// submitted by omp, not by the person.
func (r *record) statements() []statement {
	var said []statement

	add := func(kind, question, text string) {
		text = strings.ToValidUTF8(text, "\uFFFD")

		if strings.TrimSpace(text) == "" {
			return
		}

		said = append(said, statement{
			entry:    r.ID,
			part:     len(said),
			time:     r.Time,
			kind:     kind,
			question: strings.ToValidUTF8(redact.Conversation(question), "\uFFFD"),
			text:     text,
		})
	}

	// A password can be pasted right after "the password is".
	addPasted := func(words string, pasted []string) {
		parts := strings.Split(words, pastedMark)

		for i, text := range pasted {
			add(KindPasted, "", redact.After(parts[min(i, len(parts)-1)], text))
		}
	}

	switch m := &r.Message; {
	case r.ID == "" || r.Time.IsZero():
	case r.Type == "custom_message" && r.CustomType == "skill-prompt" && r.Attribution == "user" && r.Details.Name != "":
		kind, rich := KindMessage, r.Details.RichArgument
		if len(rich) == 0 {
			rich = []any{r.Details.Arguments}

			if len(r.Details.RichText) == 0 {
				kind = KindUnproven
			}
		}

		if words, pasted := typed(rich); words != "" {
			if mayHoldPaste(words) {
				kind = KindUnproven
			}

			add(kind, "", redact.Conversation("/skill:"+r.Details.Name+" "+words))
			addPasted(words, pasted)
		}
	case r.Type != "message":
	case m.Role == "user" && m.Attribution == "user" && len(m.RichText) > 0:
		// omp keeps what the person composed in richText. Neither a prompt from
		// a script nor the text a command expands to has it.
		words, pasted := typed(m.RichText)
		kind := KindMessage

		if mayHoldPaste(words) {
			kind = KindUnproven
		}

		add(kind, "", redact.Conversation(words))
		addPasted(words, pasted)
	case m.Role == "user" && m.Attribution == "user":
		add(KindUnproven, "", redact.Conversation(texts(m.Content)))
	case m.Role == "assistant" && m.StopReason == "stop":
		add(KindReply, "", redact.Conversation(texts(m.Content)))
	case m.Role == "toolResult" && m.ToolName == "ask" && !m.Details.TimedOut:
		for _, a := range m.Details.Answers {
			add(KindAnswer, a.Question, redact.Answer(a.Question, a.Answer))
		}

		for _, note := range notes(m.Details.Notes) {
			add(KindAnswer, note.Question, redact.Answer(note.Question, note.Answer))
		}
	}

	return said
}

// notes are what the person wrote next to a form's options.
func notes(value any) []answer {
	if text, ok := value.(string); ok {
		return []answer{{Answer: text}}
	}

	list, _ := value.([]any) //nolint:errcheck // Anything else is no list of notes.
	found := make([]answer, 0, len(list))

	for _, item := range list {
		note, ok := item.(map[string]any)
		if !ok {
			continue
		}

		question := field(note, "question")
		if option := field(note, "option"); option != "" {
			question += " (" + option + ")"
		}

		found = append(found, answer{Question: question, Answer: field(note, "text")})
	}

	return found
}

func field(object map[string]any, name string) string {
	text, _ := object[name].(string) //nolint:errcheck // Absent and not a text are both nothing.

	return text
}

// texts joins the text blocks of a message's content.
func texts(content any) string {
	if text, ok := content.(string); ok {
		return text
	}

	blocks, _ := content.([]any) //nolint:errcheck // Anything else has no text.
	parts := make([]string, 0, len(blocks))

	for _, item := range blocks {
		if block, ok := item.(map[string]any); ok && field(block, "type") == "text" {
			parts = append(parts, field(block, "text"))
		}
	}

	return strings.Join(parts, "\n")
}

// What stands in the person's words for what is not words. Quote takes none of
// them for something the person said.
const (
	pastedMark = "[pasted text]"
	imageMark  = "[image]"
	otherMark  = "[attachment]"
)

// mayHoldPaste reports whether words are longer than what omp shows as it is in
// the composer. It shows a longer paste as a chip, and yet saves it as plain
// text among the typed words, with nothing to tell them apart.
func mayHoldPaste(words string) bool {
	return strings.Count(strings.TrimRight(words, "\n"), "\n") >= 10 || utf8.RuneCountInString(words) > 1000
}

// typed splits what the person composed into their own words and the texts
// they pasted. Chips stand for themselves: a saved secret by its name.
func typed(rich []any) (words string, pasted []string) {
	var b strings.Builder

	for _, item := range rich {
		if text, ok := item.(string); ok {
			b.WriteString(text)

			continue
		}

		chip, ok := item.(map[string]any)
		if !ok {
			continue
		}

		switch field(chip, "type") {
		case "paste":
			b.WriteString(pastedMark)

			content := field(chip, "content")
			if lines, ok := chip["content"].([]any); ok {
				var whole strings.Builder

				for _, line := range lines {
					text, _ := line.(string) //nolint:errcheck // Pasted text is made of texts.
					whole.WriteString(text)
				}

				content = whole.String()
			}

			pasted = append(pasted, content)
		case "secret":
			b.WriteString("@s:" + field(chip, "id"))
		case "skill":
			b.WriteString("/skill:" + field(chip, "name"))
		case "mention":
			if url := field(chip, "url"); url != "" {
				b.WriteString(url)
			} else {
				b.WriteString(field(chip, "label"))
			}
		case "image":
			b.WriteString(imageMark)
		default:
			b.WriteString(otherMark)
		}
	}

	return strings.TrimSpace(b.String()), pasted
}
