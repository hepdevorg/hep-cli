package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// answersOverlap is how far a read reaches back before the last one's
	// time: an answer counts from when its transaction began, not ended.
	answersOverlap = 2 * time.Minute
	// listenCheck is how often a listener looks whether its harness and
	// session are still there.
	listenCheck = 5 * time.Second
	// The pauses after a failed read, doubling from the first to the last.
	firstRetry = 30 * time.Second
	lastRetry  = 5 * time.Minute
)

type answersFlags struct {
	session string
	wait    bool
	while   int
}

// answerView is an answer as `hep approvals answers` prints it: Images are
// the files its screenshots were saved to.
type answerView struct {
	hepa.Answer

	Images []string `json:"images,omitempty"`
}

func approvalsAnswersCommand(env *Env, envName *string) *cobra.Command {
	var flags answersFlags

	command := &cobra.Command{
		Use:   "answers [ID...]",
		Short: "Show what people answered on the proposals of this agent session",
		Long: "Show the comments and decisions people made on what this agent session proposed, and that it hasn't " +
			"read yet. Screenshots are saved to files, whose paths are shown. In omp and Claude Code, hep knows " +
			"the session. Name proposals to show every answer on them, in any terminal.\n\n" +
			"--wait keeps asking until there is an answer to tell the session of, through lost connections and " +
			"ended sign-ins, and prints who answered what, never what they wrote. The hepos plugin runs it while " +
			"the agent is idle. It exits 3 when the session proposed nothing in the last 14 days, and 6 when " +
			"another hep already waits for the session.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > hepa.MaxAnswerProposals {
				return exit.New(exit.Usage, fmt.Sprintf("name at most %d proposals", hepa.MaxAnswerProposals))
			}

			for _, id := range args {
				if err := checkProposalID(id); err != nil {
					return err
				}
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return answers(env, cmd, *envName, args, flags)
		},
	}

	command.Flags().BoolVar(&flags.wait, "wait", false, "Wait until there is an answer to tell the session of")
	command.Flags().StringVar(&flags.session, "session", "",
		"The agent session's ID (default: the one this command runs in)")
	command.Flags().IntVar(&flags.while, "while", 0, "With --wait: stop when the process with this ID ends")

	return command
}

func answers(env *Env, cmd *cobra.Command, envName string, args []string, flags answersFlags) error {
	if flags.while < 0 || flags.while != 0 && !flags.wait {
		return exit.New(exit.Usage, "--while is a process ID, with --wait")
	}

	if flags.session != "" && !sessionID.MatchString(flags.session) {
		return exit.New(exit.Usage, "--session is an agent session's ID")
	}

	session := flags.session
	if sessions := agentSessions(env.Source); session == "" && len(sessions) != 0 {
		session = sessions[0]
	}

	if session == "" && (flags.wait || len(args) == 0) {
		return exit.New(exit.Usage, "hep runs in no agent session it knows; name the proposals whose answers to show")
	}

	if flags.wait && len(args) != 0 {
		return exit.New(exit.Usage, "--wait listens for everything the session proposed; name no proposals")
	}

	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return err
	}

	var file sessionFile

	if session != "" {
		if file, err = openSession(env.Source, profile, session); err != nil {
			return err
		}
	}

	if flags.wait {
		return listen(env, cmd, profile, file, flags.while)
	}

	return showAnswers(env, cmd, profile, file, args)
}

// showAnswers prints the answers the session hasn't read, or every answer on
// the named proposals, and then records them as read.
func showAnswers(env *Env, cmd *cobra.Command, profile gateway.Profile, file sessionFile, named []string) error {
	log := &sessionLog{}

	if file.path != "" {
		var err error
		if log, err = file.read(); err != nil {
			return err
		}
	}

	views := []answerView{}

	ids := named
	if len(ids) == 0 {
		ids = log.listening(approvalsClock(env)())
	}

	if len(ids) != 0 {
		run, err := newApprovalsRun(env, cmd, profile.Name)
		if err != nil {
			return err
		}

		if views, err = run.answered(cmd.Context(), ids, func(a *hepa.Answer) bool {
			return len(named) != 0 || log.unread(a)
		}); err != nil {
			return err
		}
	}

	var err error
	if jsonOutput(cmd) {
		err = printJSON(cmd, map[string]any{"answers": views})
	} else {
		err = printAnswers(cmd, profile.Name, views, len(named) != 0)
	}

	if err != nil || file.path == "" || len(views) == 0 || len(log.Proposals) == 0 {
		return err
	}

	return file.update(func(log *sessionLog) {
		for i := range views {
			if log.unread(&views[i].Answer) {
				log.Read = append(log.Read, views[i].ID)
				delete(log.Told, views[i].ID)
			}
		}

		log.Read = log.Read[max(0, len(log.Read)-maxRead):]
	})
}

// answered reads every answer on the proposals that keep wants, and saves
// their screenshots.
func (r *approvalsRun) answered(ctx context.Context, ids []string, keep func(*hepa.Answer) bool) ([]answerView, error) {
	views := []answerView{}
	seen := map[string]bool{}

	for since, more := (time.Time{}), true; more; {
		page, err := r.client.Answers(ctx, ids, since)
		if err != nil {
			return nil, answersError(err)
		}

		fresh := false

		for i := range page.Answers {
			answer := &page.Answers[i]
			if seen[answer.ID] {
				continue
			}

			seen[answer.ID], fresh, since = true, true, answer.At

			if !keep(answer) {
				continue
			}

			view := answerView{Answer: *answer}
			if view.Images, err = r.saveImages(ctx, answer); err != nil {
				return nil, err
			}

			views = append(views, view)
		}

		more = page.More && fresh
	}

	return views, nil
}

// answersError says when hepos Approvals is older than this read.
func answersError(err error) error {
	if problem, ok := errors.AsType[*hepa.Problem](err); ok &&
		(problem.Status == http.StatusNotFound || problem.Status == http.StatusMethodNotAllowed) {
		return exit.New(exit.Blocked, "this hepos Approvals can't list answers yet; use `hep approvals status`")
	}

	return apiError(err)
}

// saveImages writes an answer's screenshots to private files.
func (r *approvalsRun) saveImages(ctx context.Context, answer *hepa.Answer) ([]string, error) {
	if answer.ImageCount == 0 {
		return nil, nil
	}

	dir, err := approvalsStateDir(r.env.Source)
	if err != nil {
		return nil, err
	}

	images, err := r.client.FeedbackImages(ctx, answer.ProposalID, answer.Revision, answer.ID)
	if err != nil {
		return nil, apiError(err)
	}

	paths := make([]string, 0, len(images))

	for i, image := range images {
		extension := map[string]string{"image/png": ".png", "image/jpeg": ".jpg"}[image.MediaType]
		if extension == "" || !sessionID.MatchString(answer.ID) {
			return nil, errors.New("hepos Approvals sent a screenshot hep doesn't know how to save")
		}

		path := filepath.Join(dir, "images", answer.ID+"-"+strconv.Itoa(i+1)+extension)
		if err = credentials.WritePrivateFile(path, image.Data); err != nil {
			return nil, err
		}

		paths = append(paths, path)
	}

	return paths, nil
}

// did is what an answer did to the proposal, in words.
func did(answer *hepa.Answer) string {
	switch answer.Decision {
	case "":
		return "commented on"
	case hepa.Approved:
		return "approved"
	case hepa.ChangesRequested:
		return "asked for changes on"
	case "rejected":
		return "rejected"
	default:
		return "answered"
	}
}

// nextStep is what the agent does with an answer to its own proposal.
func nextStep(answer *hepa.Answer) string {
	switch answer.Decision {
	case hepa.Approved:
		return "go on with the work this was for."
	case hepa.ChangesRequested:
		return "make this change, then capture and propose again with the same --id."
	case "rejected":
		return "stop this proposal, and ask the person before proposing it again."
	default:
		return "no decision yet. If it asks for a change to this proposal, make it and propose again; if it asks " +
			"something, ask or answer on its notes with `hep approvals reply`, or in the summary of your next revision."
	}
}

func who(answer *hepa.Answer) string {
	if name := gateway.Clean(answer.By, 80); name != "" {
		return name
	}

	return "Someone"
}

func printAnswers(cmd *cobra.Command, envName string, views []answerView, named bool) error {
	out := bufio.NewWriter(cmd.OutOrStdout())

	switch {
	case len(views) == 0 && named:
		fmt.Fprintln(out, "Nobody answered yet.")
	case len(views) == 0:
		fmt.Fprintln(out, "No answers this session hasn't read.")
	}

	for i := range views {
		view := &views[i]

		about := "your latest revision"
		if !view.Current {
			about = "an earlier revision"
		}

		fmt.Fprintf(out, "%s %s \"%s\" (%s, %s)\n", who(&view.Answer), did(&view.Answer),
			gateway.Clean(view.Title, 200), view.ProposalID, about)

		if view.OptionID != "" {
			fmt.Fprintf(out, "    Chose option: %s\n", gateway.Clean(view.OptionID, 64))
		}

		if view.Body != "" {
			fmt.Fprintf(out, "    %s\n", clean(view.Body))
		}

		for n, path := range view.Images {
			fmt.Fprintf(out, "    [Image %d] %s\n", n+1, path)
		}

		if !named {
			fmt.Fprintf(out, "  Next: %s\n", nextStep(&view.Answer))
		}

		if view.NoteCount != 0 && sessionID.MatchString(view.ID) {
			fmt.Fprintf(out, "  Then say on the page what you did about each note, or ask about one:\n"+
				"    hep approvals reply %s%s --done %s:1='what changed' --ask %s:2='your question'\n",
				view.ProposalID, envFlag(envName), view.ID, view.ID)
		}
	}

	return out.Flush()
}

// listen asks until there is something to tell the session, says who
// answered what, and records that it did.
func listen(env *Env, cmd *cobra.Command, profile gateway.Profile, file sessionFile, while int) error {
	// Most sessions never propose anything: say so before anything else.
	log, err := file.read()
	if err != nil {
		return err
	}

	nothing := exit.New(exit.NotFound, "this session proposed nothing in the last 14 days")
	if len(log.listening(approvalsClock(env)())) == 0 {
		return nothing
	}

	release, err := gateway.LockFile(file.path+".listen", "waiting for this session's answers", 0)
	if err != nil {
		return err
	}
	defer release()

	listener, err := newListener(env, profile, file, while)
	if err != nil {
		return err
	}
	defer listener.leave()

	var (
		run   *approvalsRun
		since time.Time
		retry = firstRetry
	)

	for {
		if log, err = file.read(); err != nil {
			return err
		}

		ids := log.listening(listener.now())
		if len(ids) == 0 {
			return nothing
		}

		// An ended sign-in or a lost network only delays: the person may sign
		// in again, or the laptop wake up.
		if run == nil {
			run, err = newApprovalsRun(env, cmd, profile.Name)
		}

		var page hepa.AnswerPage
		if err == nil {
			page, err = run.client.Answers(cmd.Context(), ids, since)
		}

		if err != nil {
			if cmd.Context().Err() != nil {
				return err
			}

			if code := exit.CodeOf(answersError(err)); code == exit.Blocked || code == exit.Usage {
				return answersError(err)
			}

			run = nil

			if err = listener.pause(cmd.Context(), retry); err != nil {
				return err
			}

			retry = min(2*retry, lastRetry)

			continue
		}

		retry = firstRetry

		var untold []hepa.Answer

		for i := range page.Answers {
			if answer := &page.Answers[i]; log.untold(answer, while) {
				untold = append(untold, *answer)
			}
		}

		if len(untold) != 0 {
			return tell(cmd, profile, file, while, untold)
		}

		if page.More {
			since = page.Answers[len(page.Answers)-1].At

			continue
		}

		since = page.Now.Add(-answersOverlap)

		if err = listener.pause(cmd.Context(), listenPause(listener.now().Sub(log.last()))); err != nil {
			return err
		}
	}
}

// listenPause is the pause between two reads: people mostly answer soon
// after a proposal, and an old one can wait a minute.
func listenPause(age time.Duration) time.Duration {
	switch {
	case age < 10*time.Minute:
		return 5 * time.Second
	case age < time.Hour:
		return 15 * time.Second
	default:
		return time.Minute
	}
}

// tell prints the note that starts the session again. It names who answered
// which proposal, and leaves what they wrote to `hep approvals answers`,
// which the agent reads as an answer of a command it ran.
func tell(cmd *cobra.Command, profile gateway.Profile, file sessionFile, process int, untold []hepa.Answer) error {
	lines := make([]string, 0, len(untold)+1)

	for i := range untold {
		answer := &untold[i]

		line := fmt.Sprintf("%s %s your proposal \"%s\" (%s).", who(answer), did(answer),
			gateway.Clean(answer.Title, 120), answer.ProposalID)
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}

	command := "hep approvals answers" + envFlag(profile.Name)

	lines = append(lines, "This is the next step of your work: run `"+command+"` to read it, and act on it.")

	if err := file.update(func(log *sessionLog) {
		if log.Told == nil {
			log.Told = map[string]toldAnswer{}
		}

		for i := range untold {
			log.Told[untold[i].ID] = toldAnswer{Times: log.Told[untold[i].ID].Times + 1, Process: process}
		}
	}); err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, map[string]any{"note": strings.Join(lines, "\n")})
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), strings.Join(lines, "\n"))

	return err
}

// envFlag is what a command hep suggests needs to reach the same environment.
func envFlag(name string) string {
	if name == gateway.DefaultEnv {
		return ""
	}

	return " --env " + name
}

// listener is one `hep approvals answers --wait`, for as long as its harness
// runs and still shows its session.
type listener struct {
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	// while is the harness's process, 0 for none. claim is the file that
	// names the session that process listens for, and session this one.
	while          int
	claim, session string
}

func newListener(env *Env, profile gateway.Profile, file sessionFile, while int) (*listener, error) {
	l := &listener{now: approvalsClock(env), sleep: sleep, while: while, session: filepath.Base(file.path)}

	if env.Approvals != nil && env.Approvals.Sleep != nil {
		l.sleep = env.Approvals.Sleep
	}

	if while == 0 {
		return l, nil
	}

	// A harness can move to another session (/clear, /new, /resume) and stay
	// the same process: the listener of its new session takes over, and the
	// plugin removes the claim when that session has none. Each environment's
	// plugin has its own listener.
	l.claim = filepath.Join(filepath.Dir(file.path), "process-"+strconv.Itoa(while)+"-"+profile.StoreName())

	return l, credentials.WritePrivateFile(l.claim, []byte(l.session))
}

// leave forgets the claim, unless another session's listener holds it now.
func (l *listener) leave() {
	if l.claim != "" && l.claimed() {
		//nolint:errcheck,gosec // A claim that stays names a listener that is gone, and the next one replaces it.
		os.Remove(l.claim)
	}
}

func (l *listener) claimed() bool {
	body, err := credentials.ReadPrivateFile(l.claim)

	return err == nil && string(body) == l.session
}

// pause waits, and ends the listener when nobody is left to tell.
func (l *listener) pause(ctx context.Context, pause time.Duration) error {
	for end := l.now().Add(pause); ; {
		if l.while != 0 && (errors.Is(unix.Kill(l.while, 0), unix.ESRCH) || !l.claimed()) {
			return exit.New(exit.NotFound, "the agent session ended")
		}

		left := end.Sub(l.now())
		if left <= 0 {
			return nil
		}

		if err := l.sleep(ctx, min(left, listenCheck)); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, pause time.Duration) error {
	timer := time.NewTimer(pause)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
