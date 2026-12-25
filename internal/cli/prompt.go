package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/style"
)

// choice is one row of a multi-select.
type choice struct {
	// label names the row; state, when set, follows it ("up to date"), and
	// mark, its icon, comes before it.
	label, state string
	mark         mark
	// note explains the row, a line per point: after it in the numbered
	// prompt (lines joined by "; "), under it while it has the cursor in the
	// terminal UI.
	note   string
	ticked bool
}

// multiSelect is a multi-select prompt on stderr.
type multiSelect struct {
	// refuse, when set, is why choices[i] cannot be ticked; nil allows it.
	refuse func(i int) error
	// cancelled is what a cancel returns; nil is a usage error.
	cancelled error
	// title asks the question, ending in a colon.
	title string
	// noun names one choice: "Tick at least one <noun>".
	noun string
	// footer follows the rows.
	footer  string
	choices []choice
	// allowNone accepts a pick of nothing.
	allowNone bool
	// one takes exactly one choice: ticking a row unticks the others, and in
	// the terminal UI the ticked row is the one under the cursor.
	one bool
}

// pick asks s on w and returns the indices of the ticked choices: in the
// terminal UI when stdin and w are a terminal it can draw on, else in the
// numbered prompt.
func (env *Env) pick(ctx context.Context, w io.Writer, s *multiSelect) ([]int, error) {
	if env.canDraw(w) {
		return env.pickUI(ctx, w, s)
	}

	return env.pickLines(w, s)
}

// canDraw: the terminal UI puts stdin, a terminal file, in raw mode and
// redraws w, a terminal too. Answers typed ahead into the line buffer, or a
// dumb terminal, keep the numbered prompt.
func (env *Env) canDraw(w io.Writer) bool {
	_, file := env.Stdin.(interface{ Fd() uintptr })

	return file && env.Terminal != nil && env.Terminal(env.Stdin) && env.Terminal(w) &&
		env.Source.Get("TERM") != "dumb" && env.input().Buffered() == 0
}

func (s *multiSelect) cancel() error {
	if s.cancelled != nil {
		return s.cancelled
	}

	return exit.New(exit.Usage, "cancelled; nothing was changed")
}

// why is why choices[i] cannot be ticked; nil when it can.
func (s *multiSelect) why(i int) error {
	if s.refuse != nil {
		return s.refuse(i)
	}

	return nil
}

func (s *multiSelect) toggle(i int) error {
	if s.one {
		if err := s.why(i); err != nil {
			return err
		}

		for j := range s.choices {
			s.choices[j].ticked = j == i
		}

		return nil
	}

	if !s.choices[i].ticked {
		if err := s.why(i); err != nil {
			return err
		}
	}

	s.choices[i].ticked = !s.choices[i].ticked

	return nil
}

// toggleAll ticks every choice that can be ticked, or unticks them all when
// they already are.
func (s *multiSelect) toggleAll() {
	tick := false

	for i, c := range s.choices {
		if !c.ticked && s.why(i) == nil {
			tick = true

			break
		}
	}

	for i := range s.choices {
		if !tick || s.why(i) == nil {
			s.choices[i].ticked = tick
		}
	}
}

func (s *multiSelect) picked() []int {
	var picked []int

	for i, c := range s.choices {
		if c.ticked {
			picked = append(picked, i)
		}
	}

	return picked
}

// unfinished is why Enter cannot finish the pick yet; "" when it can.
func (s *multiSelect) unfinished() string {
	if s.allowNone || len(s.picked()) > 0 {
		return ""
	}

	if s.one {
		return "Choose a " + s.noun + ", or q to cancel."
	}

	return "Tick at least one " + s.noun + ", or q to cancel."
}

// pickedOf are the elements of all at the picked indices.
func pickedOf[T any](all []T, picked []int) []T {
	out := make([]T, 0, len(picked))
	for _, i := range picked {
		out = append(out, all[i])
	}

	return out
}

// ---------------------------------------------------------------- numbered prompt

// pickLines is the numbered prompt: the person types the numbers to toggle.
func (env *Env) pickLines(w io.Writer, s *multiSelect) ([]int, error) {
	example := `"2 4"`
	if len(s.choices) < 4 {
		example = `"1 2"`
	}

	st := env.styleOf(w)

	for {
		fmt.Fprintln(w, st.Named(s.title))

		for i, c := range s.choices {
			c.label = st.Named(c.label)

			fmt.Fprintf(w, "  %d. %s\n", i+1, c.line())
		}

		if s.footer != "" {
			fmt.Fprintln(w, "  "+strings.ReplaceAll(s.footer, "\n", "\n  "))
		}

		switch {
		case !s.one:
			fmt.Fprintf(w, "Type numbers to toggle (e.g. %s), Enter to continue, q to cancel: ", example)
		case len(s.picked()) > 0:
			fmt.Fprint(w, "Type a number to choose, Enter for the ticked one, q to cancel: ")
		default:
			fmt.Fprint(w, "Type a number to choose, q to cancel: ")
		}

		line, err := env.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}

		answer := strings.TrimSpace(line)

		switch {
		case answer == "q" || (answer == "" && errors.Is(err, io.EOF) && line == ""):
			return nil, s.cancel()
		case answer == "":
			if why := s.unfinished(); why != "" {
				fmt.Fprintln(w, why)

				continue
			}

			return s.picked(), nil
		}

		if s.one {
			// A single answer, so nothing is left to confirm.
			if n, convErr := strconv.Atoi(answer); convErr != nil || n < 1 || n > len(s.choices) {
				fmt.Fprintln(w, "One number between 1 and", len(s.choices), "only.")
			} else if err := s.toggle(n - 1); err != nil {
				fmt.Fprintln(w, err)
			} else {
				return s.picked(), nil
			}

			continue
		}

		for field := range strings.FieldsSeq(strings.ReplaceAll(answer, ",", " ")) {
			n, convErr := strconv.Atoi(field)
			if convErr != nil || n < 1 || n > len(s.choices) {
				fmt.Fprintln(w, "Numbers between 1 and", len(s.choices), "only.")

				continue
			}

			if err := s.toggle(n - 1); err != nil {
				fmt.Fprintln(w, err)
			}
		}
	}
}

// line is c in the numbered prompt.
func (c choice) line() string {
	box := "[ ] "
	if c.ticked {
		box = "[x] "
	}

	if c.mark.ascii != "" {
		box += c.mark.ascii + " "
	}

	line := box + c.label

	if c.state != "" {
		line += " (" + c.state + ")"
	}

	if c.note != "" {
		line += ": " + strings.ReplaceAll(c.note, "\n", "; ")
	}

	return line
}

// ---------------------------------------------------------------- terminal UI

// interrupted is Ctrl+C in the terminal UI, which reads it as a key instead
// of sending SIGINT: it cancels the run's context as SIGINT does, so the run
// stops and exits interrupted.
func (env *Env) interrupted(ctx context.Context) error {
	if env.interrupt != nil {
		env.interrupt()
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	return exit.New(exit.Interrupted, "interrupted")
}

// pickHelp lists the terminal UI's keys.
const pickHelp = "↑/↓ move · space choose · enter continue"

// pickOneHelp is pickHelp where one row is chosen.
const pickOneHelp = "↑/↓ choose · enter confirm · q cancel"

var (
	pickBold   = lipgloss.NewStyle().Bold(true)
	pickAccent = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
	pickOn     = lipgloss.NewStyle().Foreground(lipgloss.Green)
	pickFaint  = lipgloss.NewStyle().Faint(true)
	pickWarn   = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
)

// padWithSpaces has stdin's terminal expand tabs. The renderer moves over blank
// columns with tabs otherwise, and some terminals copy those as tabs.
func padWithSpaces(stdin io.Reader) (restore func() error, err error) {
	file, ok := stdin.(interface{ Fd() uintptr })
	if !ok {
		return func() error { return nil }, nil
	}

	before, err := term.GetState(file.Fd())
	if err != nil {
		return nil, err
	}

	expands := *before
	expands.Oflag = expands.Oflag&^unix.TABDLY | unix.TAB3

	return func() error { return term.SetState(file.Fd(), before) }, term.SetState(file.Fd(), &expands)
}

// runUI runs model on the terminal: stdin in raw mode, drawn on w.
func (env *Env) runUI(ctx context.Context, w io.Writer, model tea.Model) (resultErr error) {
	restore, err := padWithSpaces(env.Stdin)
	if err != nil {
		return err
	}

	defer func() { resultErr = errors.Join(resultErr, restore()) }()

	program := tea.NewProgram(model,
		tea.WithContext(ctx),
		tea.WithInput(env.Stdin),
		tea.WithOutput(w),
		tea.WithEnvironment(env.Source.Environ()),
		tea.WithoutSignalHandler(),
	)
	if _, err := program.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return err
	}

	return nil
}

// pickUI is the terminal UI: arrows move, space toggles, Enter confirms. It
// leaves a one-line summary of the answer behind.
func (env *Env) pickUI(ctx context.Context, w io.Writer, s *multiSelect) ([]int, error) {
	model := &pickModel{s: s, style: env.styleOf(w), utf8: style.UTF8(env.Source)}
	if s.one {
		model.cursor = slices.IndexFunc(s.choices, func(c choice) bool { return c.ticked })
	}

	if err := env.runUI(ctx, w, model); err != nil {
		return nil, err
	}

	if model.interrupted {
		return nil, env.interrupted(ctx)
	}

	if model.result != nil {
		return nil, model.result
	}

	return s.picked(), nil
}

// pickModel is the terminal UI's state; Bubble Tea owns it while it runs.
type pickModel struct {
	s     *multiSelect
	style style.Style
	// result is the error a cancel ends the pick with.
	result error
	// status explains the last refused key.
	status string
	// cursor is the focused row, top the first row shown; width and height
	// are the terminal's, 0 until known. The cursor is -1 while nothing is
	// chosen yet in a pick of one.
	cursor, top, width, height int
	done, interrupted          bool
	// utf8 is whether the terminal shows the marks' icons.
	utf8 bool
}

func (*pickModel) Init() tea.Cmd { return nil }

func (m *pickModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		return m, m.key(msg.String())
	}

	return m, nil
}

func (m *pickModel) key(key string) tea.Cmd {
	m.status = ""
	last := len(m.s.choices) - 1

	switch key {
	case "up", "k", "shift+tab":
		if m.cursor--; m.cursor < 0 {
			m.cursor = last
		}
	case "down", "j", "tab":
		m.cursor = (m.cursor + 1) % (last + 1)
	case "home", "g":
		m.cursor = 0
	case "end", "G":
		m.cursor = last
	case "space", "x":
		if !m.s.one {
			m.toggle(m.cursor)
		}
	case "a":
		if !m.s.one {
			m.s.toggleAll()
		}
	case "enter":
		if m.status = m.s.unfinished(); m.status != "" {
			return nil
		}

		return m.finish(nil)
	case "q", "esc":
		return m.finish(m.s.cancel())
	case "ctrl+c":
		m.interrupted = true

		return m.finish(m.s.cancel())
	default:
		// With more than 9 rows a digit may be the first of two.
		if n, err := strconv.Atoi(key); err == nil && n >= 1 && n <= last+1 && last < 9 {
			m.cursor = n - 1
			if !m.s.one {
				m.toggle(m.cursor)
			}
		}
	}

	if m.s.one && m.cursor >= 0 {
		m.toggle(m.cursor)
	}

	return nil
}

func (m *pickModel) toggle(i int) {
	if err := m.s.toggle(i); err != nil {
		m.status = err.Error()
	}
}

func (m *pickModel) finish(result error) tea.Cmd {
	m.result, m.done = result, true

	return tea.Quit
}

func (m *pickModel) View() tea.View {
	if m.done {
		return tea.NewView(m.summary())
	}

	var b strings.Builder

	b.WriteString(m.wrap(m.style.NamedIn(pickBold, m.s.title)))

	note := ""
	if m.cursor >= 0 {
		if c := m.s.choices[m.cursor]; c.note != "" {
			note = m.wrapIndented(pickFaint.Render(c.note), "      ")
		}
	}

	status := ""
	if m.status != "" {
		status = m.wrapIndented(pickWarn.Render(m.status), "  ")
	}

	footer := ""
	if m.s.footer != "" {
		footer = m.wrapIndented(pickFaint.Render(m.s.footer), "  ")
	}

	first, end := m.window(lines(b.String()) + lines(note) + lines(status) + lines(footer) + 1)

	if first > 0 {
		b.WriteString("\n" + pickFaint.Render(fmt.Sprintf("    ↑ %d more", first)))
	}

	for i := first; i < end; i++ {
		b.WriteString("\n" + m.row(i))

		if i == m.cursor && note != "" {
			b.WriteString("\n" + note)
		}
	}

	if end < len(m.s.choices) {
		b.WriteString("\n" + pickFaint.Render(fmt.Sprintf("    ↓ %d more", len(m.s.choices)-end)))
	}

	for _, text := range []string{footer, status} {
		if text != "" {
			b.WriteString("\n" + text)
		}
	}

	help := pickHelp
	if m.s.one {
		help = pickOneHelp
	}

	b.WriteString("\n" + m.truncate(pickFaint.Render("  "+help)))

	return tea.NewView(b.String())
}

// window is the range of rows that fits the terminal beside used lines of
// title, note, footer, status and help, keeping the cursor in it.
func (m *pickModel) window(used int) (first, end int) {
	n := len(m.s.choices)
	if m.height == 0 || n <= m.height-used {
		return 0, n
	}

	// Two lines tell how many rows are hidden above and below.
	room := max(m.height-used-2, 1)
	cursor := max(m.cursor, 0)

	switch {
	case cursor < m.top:
		m.top = cursor
	case cursor >= m.top+room:
		m.top = cursor - room + 1
	}

	m.top = min(m.top, n-room)

	return m.top, m.top + room
}

func (m *pickModel) row(i int) string {
	c := m.s.choices[i]

	pointer := "  "
	if i == m.cursor {
		pointer = pickAccent.Render("❯ ")
	}

	box, label := pickFaint.Render("○"), c.label
	if c.ticked {
		box = pickOn.Render("◉")
	}

	if i == m.cursor {
		label = m.style.NamedIn(pickAccent, label)
	} else {
		label = m.style.Named(label)
	}

	if c.mark.icon != "" {
		box += " " + c.mark.in(m.utf8)
	}

	line := "  " + pointer + box + " " + label

	if c.state != "" {
		width := 0
		for _, other := range m.s.choices {
			width = max(width, ansi.StringWidth(other.label))
		}

		line += strings.Repeat(" ", width-ansi.StringWidth(c.label)+2) + pickFaint.Render(c.state)
	}

	return m.truncate(line)
}

// summary replaces the UI once it ends: the question and its answer.
func (m *pickModel) summary() string {
	title := strings.TrimSuffix(m.s.title, ":")
	if m.result != nil {
		return m.wrap(pickFaint.Render("✗ "+title)) + "\n"
	}

	var labels []string
	for _, i := range m.s.picked() {
		labels = append(labels, m.s.choices[i].label)
	}

	answer := pickFaint.Render("none")
	if len(labels) > 0 {
		answer = pickAccent.Render(strings.Join(labels, ", "))
	}

	return m.wrap(pickOn.Render("✓")+" "+m.style.NamedIn(pickBold, title)+" "+answer) + "\n"
}

func (m *pickModel) truncate(line string) string {
	if m.width == 0 {
		return line
	}

	return ansi.Truncate(line, m.width, "…")
}

func (m *pickModel) wrap(text string) string {
	if m.width == 0 {
		return text
	}

	return ansi.Wrap(text, m.width, "")
}

// wrapIndented wraps text below the terminal width less indent, and indents
// every line.
func (m *pickModel) wrapIndented(text, indent string) string {
	if m.width > len(indent) {
		text = ansi.Wrap(text, m.width-len(indent), "")
	}

	return indent + strings.ReplaceAll(text, "\n", "\n"+indent)
}

func lines(text string) int {
	if text == "" {
		return 0
	}

	return strings.Count(text, "\n") + 1
}

// ---------------------------------------------------------------- yes/no

// confirm asks question on w and reports a yes; no is the default. In the
// terminal UI y or n answers, arrows choose and Enter confirms; elsewhere it
// reads a line ("[y/N]").
func (env *Env) confirm(ctx context.Context, w io.Writer, question string) (bool, error) {
	if env.canDraw(w) {
		model := &confirmModel{question: question}
		if err := env.runUI(ctx, w, model); err != nil {
			return false, err
		}

		if model.interrupted {
			return false, env.interrupted(ctx)
		}

		return model.yes, nil
	}

	fmt.Fprint(w, question+" [y/N] ")

	line, err := env.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}

	answer := strings.ToLower(strings.TrimSpace(line))

	return answer == "y" || answer == "yes", nil
}

// confirmHelp lists the yes/no prompt's keys.
const confirmHelp = "y/n answer · ←/→ choose · enter confirm"

// confirmModel is the yes/no prompt's state; Bubble Tea owns it while it
// runs.
type confirmModel struct {
	question string
	width    int
	// interrupted is Ctrl+C; yes is false with it.
	yes, done, interrupted bool
}

func (*confirmModel) Init() tea.Cmd { return nil }

func (m *confirmModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
	case tea.KeyPressMsg:
		switch msg.String() {
		case "y", "Y":
			m.yes, m.done = true, true
		case "n", "N", "q", "esc":
			m.yes, m.done = false, true
		case "left", "right", "h", "l", "tab", "shift+tab":
			m.yes = !m.yes
		case "enter":
			m.done = true
		case "ctrl+c":
			m.yes, m.interrupted, m.done = false, true, true
		}
	}

	if m.done {
		return m, tea.Quit
	}

	return m, nil
}

func (m *confirmModel) View() tea.View {
	if m.done {
		mark, answer := pickFaint.Render("✗"), pickFaint.Render("No")
		if m.interrupted {
			answer = ""
		}

		if m.yes {
			mark, answer = pickOn.Render("✓"), pickAccent.Render("Yes")
		}

		return tea.NewView(m.wrap(mark+" "+pickBold.Render(m.question)+" "+answer) + "\n")
	}

	yes, no := pickFaint.Render("Yes"), pickAccent.Underline(true).Render("No")
	if m.yes {
		yes, no = pickAccent.Underline(true).Render("Yes"), pickFaint.Render("No")
	}

	return tea.NewView(m.wrap(pickBold.Render(m.question)+"  "+yes+pickFaint.Render(" / ")+no) + "\n" +
		pickFaint.Render("  "+confirmHelp))
}

func (m *confirmModel) wrap(text string) string {
	if m.width == 0 {
		return text
	}

	return ansi.Wrap(text, m.width, "")
}
