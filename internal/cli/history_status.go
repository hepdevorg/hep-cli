package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/daemon"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/history"
	"github.com/hepdevorg/hep-cli/internal/redact"
)

// historyStatus is what `hep history status` reports.
type historyStatus struct {
	*history.Totals

	// On is whether a search may read; Why says why not.
	On  bool   `json:"on"`
	Why string `json:"off_because,omitempty"`
	// Started is whether there is a history: the first search makes it.
	Started bool `json:"started"`
	// Complete is false until every conversation there was is in, with what the
	// search by meaning needs.
	Complete bool     `json:"complete"`
	Config   string   `json:"config"`
	Reads    []string `json:"reads,omitempty"`
	// Limit is the one profile the person chose with `hep history setup`, which
	// hep had until v0.1.41.
	Limit    string            `json:"limited_to,omitempty"`
	File     string            `json:"file,omitempty"`
	Bytes    int64             `json:"file_bytes,omitempty"`
	Model    string            `json:"model,omitempty"`
	Models   int64             `json:"model_bytes,omitempty"`
	Key      string            `json:"key,omitempty"`
	Excluded *history.Excluded `json:"excluded,omitempty"`
	// Hidden counts what is left out where Excluded doesn't say it.
	Hidden     int                `json:"excluded_hidden,omitempty"`
	Background *historyBackground `json:"background"`
}

func (c historyCommands) status() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Say whether it is on, what it holds and what its background process does",
		Long: "Say whether hep history is on, what it reads and holds, where, what is left out, and whether its background " +
			"process runs: since when, with how much memory, and what it does. It starts nothing. Inside a harness it counts " +
			"what that profile sees.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			status, err := c.report(cmd.Context())
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return historyJSON(cmd, status)
			}

			return status.write(cmd.OutOrStdout())
		},
	}
}

func (c historyCommands) report(ctx context.Context) (status *historyStatus, err error) {
	status = &historyStatus{On: true}

	if status.Config, err = c.configPath(); err != nil {
		return nil, err
	}

	if status.Background, err = c.state(ctx); err != nil {
		return nil, err
	}

	policy, err := c.policy(ctx)
	if err != nil {
		status.On, status.Why = false, err.Error()
	}

	visible := []string{}
	if policy != nil {
		// Who can't be told apart is shown totals of nothing, and no error.
		if seen, err := policy.visible(c.caller("")); err == nil {
			visible = seen
		}

		for _, source := range policy.sources.List {
			if visible == nil || slices.Contains(visible, source.ID) {
				status.Reads = append(status.Reads, source.ID)
			}
		}

		if visible == nil || slices.Contains(visible, policy.chosen) {
			status.Limit = policy.chosen
		}
	}

	run, err := c.open(ctx, policy, history.AnswerPatience)
	if errors.Is(err, history.ErrNone) {
		return status, c.reportKept(status, visible)
	}

	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, run.Close()) }()

	dir, err := c.dir()
	if err != nil {
		return nil, err
	}

	run.Visible = visible
	status.Started, status.File = true, filepath.Join(dir, "history.db")
	status.Model, status.Key = run.model.Name, "none"

	if status.Totals, err = run.Totals(); err != nil {
		return nil, err
	}

	if status.Complete, err = run.Finished(); err != nil {
		return nil, err
	}

	if status.Excluded, err = run.Excluded(); err != nil {
		return nil, err
	}

	// What was left out since the last answer is still in, and is named no more.
	status.Projects = slices.DeleteFunc(status.Projects, func(p history.Project) bool {
		out, err := status.Excluded.LeavesOutSession(history.Session{Directories: []string{p.Directory}})

		return err == nil && out
	})

	status.hide(visible)

	if !c.hooks().Plain {
		_, location, err := c.key(dir)
		if err != nil {
			return nil, err
		}

		status.Key = string(location)
	}

	return status, status.measure(dir)
}

// reportKept adds what is left out while there is no history.
func (c historyCommands) reportKept(status *historyStatus, visible []string) error {
	kept, err := c.kept()
	if err != nil {
		return nil //nolint:nilerr // Why says it.
	}

	status.Excluded = &history.Excluded{
		Projects: append([]string{}, kept.Projects...),
		Sessions: append([]string{}, kept.Sessions...),
	}
	status.hide(visible)

	return nil
}

// hide leaves an agent the number of what is left out: whose it is is not known.
func (s *historyStatus) hide(visible []string) {
	if visible != nil {
		s.Hidden = len(s.Excluded.Projects) + len(s.Excluded.Sessions)
		s.Excluded = &history.Excluded{Projects: []string{}, Sessions: []string{}}
	}

	for i, directory := range s.Excluded.Projects {
		s.Excluded.Projects[i] = redact.Credentials(directory)
	}
}

func (s *historyStatus) measure(dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // another command's log, closed meanwhile
		}

		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // as above
		}

		if err != nil {
			return err
		}

		if filepath.Dir(path) == dir {
			s.Bytes += info.Size()
		} else {
			s.Models += info.Size()
		}

		return nil
	})
}

func (s *historyStatus) write(out io.Writer) error {
	switch {
	case !s.On:
		fmt.Fprintln(out, terminalText(s.Why))
	case !s.Started:
		fmt.Fprintln(out, "hep history has read nothing yet. The first `hep history search` starts it.")
	case s.Complete:
		fmt.Fprintln(out, "hep history is on.")
	default:
		fmt.Fprintln(out, "hep history is on, and has not taken in everything yet.")
	}

	for _, id := range s.Reads {
		fmt.Fprintf(out, "Reads      %s\n", terminalText(id))
	}

	fmt.Fprintf(out, "Settings   %s\n", terminalText(s.Config))

	if s.Limit != "" {
		fmt.Fprintf(
			out,
			"Limit      only %s, as chosen with `hep history setup`; `profiles` in the settings changes it\n",
			terminalText(s.Limit),
		)
	}

	s.Background.write(out, s.On)

	if !s.Started {
		s.writeLeftOut(out)

		return nil
	}

	key := "in the OS credential store"
	if s.Key == string(credentials.InFile) {
		key = "in a private file, so anything that can read your files can read the history"
	}

	fmt.Fprintf(out, "Holds      %s from your side and %s of your assistants', from %s\n", count(s.Person, "message"),
		count(s.Assistant, "answer"), count(s.Sessions, "session"))
	fmt.Fprintf(
		out,
		"File       %s (%.1f MB, encrypted; its key is %s)\n",
		terminalText(s.File),
		float64(s.Bytes)/1e6,
		key,
	)

	if s.Models > 0 {
		fmt.Fprintf(out, "Model      %s (%.0f MB)\n", s.Model, float64(s.Models)/1e6)
	} else {
		fmt.Fprintf(out, "Model      %s is not downloaded yet, so searches go by exact words only\n", s.Model)
	}

	for _, p := range s.Projects {
		fmt.Fprintf(out, "Project    %s (%s, %s)\n", folder(p.Directory), count(p.Sessions, "session"),
			count(p.Messages, "message"))
	}

	s.writeLeftOut(out)

	if s.Pending > 0 {
		fmt.Fprintf(out, "Preparing  %s can only be found by exact words so far\n", count(s.Pending, "message"))
	}

	if s.Purging {
		fmt.Fprintln(out, "Deleting   "+history.ErrDeletionPending.Error())
	}

	return nil
}

func (s *historyStatus) writeLeftOut(out io.Writer) {
	if s.Excluded != nil {
		for _, left := range slices.Concat(s.Excluded.Projects, s.Excluded.Sessions) {
			fmt.Fprintf(out, "Left out   %s\n", folder(left))
		}
	}

	if s.Hidden > 0 {
		fmt.Fprintf(
			out,
			"Left out   projects or sessions: %d; `hep history status` in your own terminal lists them\n",
			s.Hidden,
		)
	}
}

func (b *historyBackground) write(out io.Writer, on bool) {
	if !b.Running {
		text := "Process    no background process runs"
		if on {
			text += "; a search starts it"
		}

		fmt.Fprintln(out, text)

		return
	}

	if b.PID == 0 {
		fmt.Fprintln(out, "Process    "+terminalText(b.Doing))

		return
	}

	text := "Process    PID " + strconv.Itoa(b.PID)
	if b.Since != nil {
		text += ", since " + b.Since.Local().Format(time.DateTime)
	}

	if b.Memory > 0 {
		text += fmt.Sprintf(", %.0f MB of memory", float64(b.Memory)/1e6)
	}

	fmt.Fprintln(out, text+"; it does: "+terminalText(b.Doing))

	if b.Failed != "" {
		fmt.Fprintln(out, "           last failure: "+terminalText(b.Failed))
	}
}

func (c historyCommands) off() *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "off",
		Short: "Turn it off for good and delete the history, its key and the search model",
		Long: "Turn it off: end the background process and delete the history's file, its key, the search model and the log. " +
			"omp's own files stay. Without the key, copies of the file in a backup can't be read.\n\n" +
			"It stays off: no search turns it on again, only a person with `hep history on`. What you left out with `hep history " +
			"forget` is kept for that, in a private file.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return c.runOff(cmd, yes) },
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Do not ask for confirmation")

	return cmd
}

func (c historyCommands) runOff(cmd *cobra.Command, yes bool) error {
	if err := c.elsewhere(); err != nil {
		return err
	}

	dir, err := c.dir()
	if err != nil {
		return err
	}

	path, err := c.configPath()
	if err != nil {
		return err
	}

	// Where the history goes by another history.yaml, this command has other
	// variables than the person: its key can be elsewhere, too.
	if _, err = c.boundNow(path); errors.Is(err, errHistoryOther) {
		return err
	}

	kept, bound := &historyKept{}, &historyBound{}

	unkept := readHistoryFile(dir+historyKeptFile, kept)

	unbound := readHistoryFile(dir+historyBoundFile, bound)
	if unbound != nil {
		bound = &historyBound{}
	}

	// A history has that file from its start. Without it nothing says that nothing
	// was left out.
	if !kept.Begun && unkept == nil && (bound.Config != "" || unbound != nil) {
		unkept = errHistoryLost
	}

	_, err = os.Lstat(dir)
	gone := errors.Is(err, fs.ErrNotExist)

	if err = c.sure(
		cmd,
		yes || gone,
		"Delete the history, its key and the search model, and keep it off?",
	); err != nil {
		return err
	}

	err = c.quietly(cmd.Context(), func(lock *daemon.Lock) error {
		if !kept.Off || kept.Lost || bound.Config == "" || unkept != nil {
			if err := c.rescue(cmd.Context(), dir, kept, bound, unkept, unbound); err != nil {
				return err
			}
		}

		// Off first: whatever fails after this, nothing is read any more.
		kept.Off = true

		if err := c.locked(func() error { return c.keep(kept) }); err != nil {
			return err
		}

		if kept.Lost {
			c.env.noteOnce(
				"hep: what you left out with `hep history forget` could not be read. hep history reads nothing " +
					"until a person has written it in history.yaml and run `hep history on`",
			)
		}

		if err := c.remove(dir, gone); err != nil {
			return err
		}

		return lock.Clear()
	})
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return historyJSON(cmd, struct {
			On bool `json:"on"`
		}{})
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(),
		"hep history is off and stays off. Its file, its key and the search model are deleted.")

	return err
}

// remove deletes the key first: without it, what is left of the file on the
// disk or in a backup is unreadable. While the key can't be deleted the empty
// directory stays, and the next off tries again.
func (c historyCommands) remove(dir string, gone bool) error {
	if gone {
		// The directory can have gone without its key.
		err := c.removeKey(dir)
		if errors.Is(err, credentials.ErrUnavailable) {
			c.env.noteOnce("hep: the OS credential store can't be reached, to see that no key was left there")

			return nil
		}

		return err
	}

	unlock, err := gateway.LockFile(dir+historyLockFile, "starting hep history", time.Second)
	if err != nil {
		return err
	}
	defer unlock()

	if keyErr := c.removeKey(dir); keyErr != nil {
		return errors.Join(
			exit.With(
				exit.CodeOf(keyErr),
				fmt.Errorf("the history is deleted, but its key could not be: %w; run `hep history off` "+
					"again once the OS credential store can be reached", keyErr),
			),
			history.Remove(dir),
		)
	}

	// A search that began before can still have the database open and make its
	// side files once more; no new one begins.
	for end := time.Now().Add(5 * time.Second); ; <-time.After(20 * time.Millisecond) {
		if err = os.RemoveAll(dir); !errors.Is(err, syscall.ENOTEMPTY) || time.Now().After(end) {
			return err
		}
	}
}

// lost is whether nobody knows any more what was left out: a history that is still
// there does.
func (c historyCommands) lost() (bool, error) {
	dir, err := c.dir()
	if err != nil {
		return false, err
	}

	found, err := history.Exists(dir)
	if err != nil || found {
		return false, err
	}

	kept, bound := &historyKept{}, &historyBound{}
	err = errors.Join(readHistoryFile(dir+historyKeptFile, kept), readHistoryFile(dir+historyBoundFile, bound))

	return kept.Lost || bound.Config != "" && !kept.Begun, err
}

// allow undoes `off`, and has the history go by the history.yaml in path. What is
// lost stays lost: the person was told.
func (c historyCommands) allow(ctx context.Context, path string) error {
	dir, err := c.dir()
	if err != nil {
		return err
	}

	kept, bound := &historyKept{}, &historyBound{}

	if err = errors.Join(
		readHistoryFile(dir+historyKeptFile, kept),
		readHistoryFile(dir+historyBoundFile, bound),
	); err != nil {
		return err
	}

	// `off` could not delete a history that alone knows what is left out.
	if found, err := history.Exists(dir); err != nil {
		return err
	} else if found && (bound.Config == "" || kept.Lost) {
		if err = c.carry(ctx, dir, path, bound); err != nil {
			return err
		}

		if kept, err = c.kept(); err != nil {
			return err
		}
	}

	// Someone deleted what it went by, which could be the profile chosen before.
	bound.Unknown = bound.Unknown || kept.Begun && bound.Config == ""

	if bound.State == "" {
		if bound.State, err = c.stateDir(); err != nil {
			return err
		}
	}

	// It begins anew, and so says what it reads again.
	if err = os.Remove(dir + historyToldFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	bound.Config, bound.Moved = path, true
	kept.Off, kept.Lost, kept.Begun = false, false, true

	return c.locked(func() error {
		return errors.Join(writeHistoryFile(dir+historyBoundFile, bound), c.keep(kept))
	})
}

func (c historyCommands) removeKey(dir string) error {
	if c.hooks().Plain {
		return nil // none was made
	}

	store, name, err := c.keys(dir)
	if err != nil {
		return err
	}

	return store.Delete(name)
}

func (c historyCommands) on() *cobra.Command {
	return &cobra.Command{
		Use:   "on",
		Short: "Let hep history read again after `hep history off`; a person does this",
		Long: "Let the next search start hep history again after `hep history off`. It asks you at a terminal, and there is no " +
			"--yes. (A program that drives your own terminal could still answer for you.) What you had left out stays left out.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			text := "hep history is not off."

			_, err := c.policy(cmd.Context())
			if errors.Is(err, errHistoryOff) || errors.Is(err, errHistoryOther) || errors.Is(err, errHistoryLost) {
				if !c.interactive() {
					return exit.New(exit.Blocked, "turning hep history on again needs a person at a terminal")
				}

				path, e := c.configPath()
				if e != nil {
					return e
				}

				lost, e := c.lost()
				if e != nil {
					return e
				}

				if lost {
					fmt.Fprintf(
						cmd.ErrOrStderr(),
						"hep: what you had left out with `hep history forget` is lost, and is read again "+
							"after a yes. First write it under exclude_projects in %s\n",
						terminalText(path),
					)
				}

				if err = c.sure(cmd, false, "Read your agent conversations again, from the next search on, by "+
					terminalText(path)+"?"); err != nil {
					return err
				}

				if err = c.allow(cmd.Context(), path); err != nil {
					return err
				}

				text = "hep history is on again. The next search starts it."
				_, err = c.policy(cmd.Context())
			}

			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return historyJSON(cmd, struct {
					On bool `json:"on"`
				}{true})
			}

			_, err = fmt.Fprintln(cmd.OutOrStdout(), text)

			return err
		},
	}
}
