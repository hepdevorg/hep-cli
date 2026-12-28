package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/history"
)

// historyConfig is history.yaml, which a person may write. hep only reads it.
type historyConfig struct {
	Enabled   *bool `yaml:"enabled"`
	Harnesses struct {
		Exclude []string `yaml:"exclude"`
	} `yaml:"harnesses"`
	ExcludeProjects []string `yaml:"exclude_projects"`
	// Profiles are those that are read; nil is all.
	Profiles []string `yaml:"profiles"`
	// LinkedProfiles are groups of profiles that see each other's conversations.
	LinkedProfiles [][]string `yaml:"linked_profiles"`
}

// harnesses hep history knows by name. It reads omp's conversations so far.
var historyHarnesses = []string{"omp", "claude", "codex", "pi", "opencode", "kiro", "gemini"}

// historyPolicy is what may be read, and who may see what.
type historyPolicy struct {
	left    [][]string
	links   [][]string
	sources history.Sources
	// chosen is the one profile `hep history setup` was told to read, while that
	// still limits what is read.
	chosen string
}

// historyKept is what outlives `hep history off`: that it is off, and what the
// person had left out with `hep history forget`.
//
// It has them from the moment they are left out, beside the history itself: `off`
// must not depend on a key, a credential store or a variable to know them.
type historyKept struct {
	Off bool `json:"off"`
	// Begun is whether there was a history, and so a file of what it goes by.
	Begun bool `json:"begun,omitempty"`
	// Lost is whether they could not be read when the history was deleted. Nothing is
	// read then until a person says so.
	Lost     bool     `json:"lost,omitempty"`
	Projects []string `json:"projects,omitempty"`
	Sessions []string `json:"sessions,omitempty"`
}

func (k *historyKept) add(projects, sessions []string) {
	for _, name := range projects {
		if !slices.Contains(k.Projects, name) {
			k.Projects = append(k.Projects, name)
		}
	}

	for _, id := range sessions {
		if !slices.Contains(k.Sessions, id) {
			k.Sessions = append(k.Sessions, id)
		}
	}
}

func (c historyCommands) configPath() (string, error) {
	dir, err := c.env.Source.Dir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "history.yaml"), nil
}

// historyBound is what the history in a directory goes by: the one history.yaml,
// and those of its exclude_projects that were once found to be right. A directory
// can be deleted later, and its conversations with it.
type historyBound struct {
	Config string `json:"config,omitempty"`
	// Moved is whether a person said that Config is right.
	Moved bool `json:"config_moved,omitempty"`
	// State is the directory of the background process.
	State    string   `json:"state,omitempty"`
	Projects []string `json:"projects,omitempty"`
	// Profile is the one that `hep history setup` was told to read, which hep had
	// until v0.1.41 and which promised to read no other. It counts until
	// history.yaml has profiles. Unknown is a choice that could not be read.
	Profile string `json:"profile,omitempty"`
	Unknown bool   `json:"profile_unknown,omitempty"`
}

// The files of hep's own beside the history's directory, which outlive `off`.
const (
	historyKeptFile  = "-left-out.json"
	historyBoundFile = "-settings.json"
	historyLockFile  = ".lock"
	// historyToldFile is there once the person was told what hep reads.
	historyToldFile = ".told"
)

// usual are the history's directory and history.yaml of this home without any
// variable of the caller's.
func (c historyCommands) usual() (dir, path string, err error) {
	home, err := c.env.Source.Home()
	if err != nil {
		return "", "", err
	}

	plain := c
	env := *c.env
	env.Source = config.Source{"HOME": home}
	plain.env = &env

	if dir, err = plain.dir(); err != nil {
		return "", "", err
	}

	path, err = plain.configPath()

	return dir, path, err
}

func (c historyCommands) kept() (*historyKept, error) {
	dir, err := c.dir()
	if err != nil {
		return nil, err
	}

	kept := &historyKept{}

	return kept, readHistoryFile(dir+historyKeptFile, kept)
}

// readHistoryFile reads one of hep's own files; a missing one changes nothing.
func readHistoryFile(path string, into any) error {
	body, err := os.ReadFile(path) //nolint:gosec // G304: hep's own file.
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err == nil && sonic.Unmarshal(body, into) != nil {
		err = errors.New("it is not what hep wrote")
	}

	if err != nil {
		return exit.With(exit.Blocked, fmt.Errorf("hep history reads nothing: %s, which says whether it is off and "+
			"what it goes by, can't be read: %w. A person can start again in a terminal, with `hep history off` and "+
			"`hep history on`", terminalText(path), err))
	}

	return nil
}

// keep writes kept for a caller that has the lock (locked).
func (c historyCommands) keep(kept *historyKept) error {
	dir, err := c.dir()
	if err != nil {
		return err
	}

	return writeHistoryFile(dir+historyKeptFile, kept)
}

// locked runs do while no other command begins a history or changes one of hep's
// files beside it.
func (c historyCommands) locked(do func() error) error {
	dir, err := c.dir()
	if err != nil {
		return err
	}

	unlock, err := gateway.LockFile(dir+historyLockFile, "starting hep history", history.Patience)
	if err != nil {
		return err
	}
	defer unlock()

	return do()
}

// alsoLeftOut adds to what is kept beside the history.
func (c historyCommands) alsoLeftOut(projects, sessions []string) error {
	kept, err := c.kept()
	if err != nil {
		return err
	}

	known := len(kept.Projects) + len(kept.Sessions)

	kept.add(projects, sessions)

	if known == len(kept.Projects)+len(kept.Sessions) {
		return nil
	}

	return c.locked(func() error {
		if kept, err = c.kept(); err != nil {
			return err
		}

		kept.add(projects, sessions)

		return c.keep(kept)
	})
}

// mirror keeps the other names beside the history that a reading found for what is
// left out.
func (c historyCommands) mirror(run *historyRun) error {
	left, err := run.Recorded()
	if err != nil {
		return err
	}

	return c.alsoLeftOut(left.Projects, left.Sessions)
}

func writeHistoryFile(path string, what any) error {
	body, err := sonic.Marshal(what)
	if err != nil {
		return err
	}

	return gateway.WritePrivate(path, body)
}

var (
	errHistoryOff = exit.New(exit.Blocked,
		"hep history is off, and no search turns it on; a person does, in a terminal, with `hep history on`")
	errHistoryLost = exit.New(
		exit.Blocked,
		"hep history reads nothing: what you left out with `hep history forget` is lost. A "+
			"person can write it under exclude_projects in history.yaml, and then run `hep history on` in a terminal",
	)
	errHistoryOther = exit.New(exit.Blocked, "hep history reads nothing here: this command has another history.yaml "+
		"(XDG_CONFIG_HOME) than the one the history goes by, or than the one in ~/.config/hep. If you moved the file, run "+
		"`hep history on` in your terminal")
	errHistoryElsewhere = exit.New(
		exit.Blocked,
		"hep history does nothing here: this command has another data directory "+
			"(XDG_DATA_HOME), and there is a history, or what one goes by, in ~/.local/share/hep. If you moved your data, move the "+
			"history files there too",
	)
	errHistoryDisabled = exit.New(exit.Blocked, "hep history is off: history.yaml says enabled: false")
)

// policy is the one check of whether anything may be read: every command, and
// the background process before every answer and every reading, starts here. An
// error means nothing is read.
func (c historyCommands) policy(ctx context.Context) (*historyPolicy, error) {
	path, err := c.configPath()
	if err != nil {
		return nil, err
	}

	bound, err := c.boundNow(path)
	if err != nil {
		return nil, err
	}

	wrong := func(err error) error {
		return exit.With(
			exit.Blocked,
			fmt.Errorf("hep history reads nothing until %s is right: %w", terminalText(path), err),
		)
	}

	settings, err := readHistoryConfig(path)
	if err != nil {
		return nil, wrong(err)
	}

	if settings.Enabled != nil && !*settings.Enabled {
		return nil, errHistoryDisabled
	}

	policy := &historyPolicy{links: settings.LinkedProfiles}

	home, err := c.env.Source.Home()
	if err != nil {
		return nil, err
	}

	if policy.sources, err = historySources(home, settings.Harnesses.Exclude); err != nil {
		return nil, err
	}

	dir, err := c.dir()
	if err != nil {
		return nil, err
	}

	begun, err := history.Exists(dir)
	if err != nil {
		return nil, err
	}

	// Also what someone deleted since: a list begun anew would lack the rest.
	if _, err = os.Lstat(dir + historyKeptFile); begun && (bound.Config == "" || errors.Is(err, fs.ErrNotExist)) {
		if err = c.carry(ctx, dir, path, bound); err != nil {
			return nil, err // The next command tries again.
		}
	}

	fresh := *bound

	if err = policy.limit(settings.Profiles, &fresh); err != nil {
		return nil, wrong(err)
	}

	for i, project := range settings.ExcludeProjects {
		if rest, ok := strings.CutPrefix(project, "~/"); ok {
			project = filepath.Join(home, rest)
		}

		if !filepath.IsAbs(project) {
			return nil, wrong(fmt.Errorf("exclude_projects, entry %d: write the whole path, or one from ~/", i+1))
		}

		names, err := history.Names(c.disk(), project)
		if err != nil {
			return nil, wrong(fmt.Errorf("exclude_projects, entry %d: %w", i+1, err))
		}

		if !slices.Contains(fresh.Projects, project) {
			if !c.isProject(names, policy.sources) {
				return nil, wrong(
					fmt.Errorf("exclude_projects, entry %d: there is no such directory, and no conversation "+
						"from there; is it misspelled? Patterns such as * don't work", i+1),
				)
			}

			fresh.Projects = append(slices.Clip(fresh.Projects), project)
		}

		policy.left = append(policy.left, names)
	}

	// Before the first search nothing is written.
	if !begun || len(fresh.Projects) == len(bound.Projects) {
		return policy, nil
	}

	return policy, writeHistoryFile(dir+historyBoundFile, fresh)
}

// carry takes over, once, what only a history of an earlier hep knows: what the
// person left out, and the profile they chose with `hep history setup`. Until that
// is written down nothing is read.
func (c historyCommands) carry(ctx context.Context, dir, path string, bound *historyBound) error {
	before, err := c.look(ctx, dir)
	if err != nil {
		return exit.With(
			exit.Blocked,
			fmt.Errorf("hep history reads nothing: it can't tell what you left out, or which "+
				"profile you chose with `hep history setup`: %w", err),
		)
	}

	unlock, err := gateway.LockFile(dir+historyLockFile, "starting hep history", history.Patience)
	if err != nil {
		return err
	}
	defer unlock()

	kept, err := c.kept()
	if err != nil {
		return err
	}

	kept.add(before.Projects, before.LeftSessions)
	kept.Begun = true

	if err = c.keep(kept); err != nil {
		return err
	}

	if bound.Config != "" {
		return nil
	}

	return c.bind(dir, path, before, bound)
}

// look reads what the history in dir knows of that.
func (c historyCommands) look(ctx context.Context, dir string) (*history.Before, error) {
	var (
		key []byte
		err error
	)

	if !c.hooks().Plain {
		if key, _, err = c.key(dir); err != nil {
			return nil, err
		}
	}

	return history.Look(ctx, dir, key, history.AnswerPatience)
}

// bind has the history in dir go by path from now on, with the profile chosen
// before; nil is a choice that can't be known.
func (c historyCommands) bind(dir, path string, before *history.Before, bound *historyBound) (err error) {
	bound.Config = path

	if bound.State, err = c.stateDir(); err != nil {
		return err
	}

	bound.Unknown = before == nil

	if before != nil && before.Profile != "" {
		if bound.Profile, err = c.chosen(before); err != nil {
			return err
		}

		// It means other conversations now, or none.
		bound.Unknown = bound.Profile == ""
	}

	return writeHistoryFile(dir+historyBoundFile, bound)
}

// noteChoice has a new history know the choice as the first version's did, should the
// file beside it be lost.
func (c historyCommands) noteChoice(store *history.Store, bound *historyBound) error {
	if bound.Profile == "" && !bound.Unknown {
		return nil
	}

	home, err := c.env.Source.Home()
	if err != nil {
		return err
	}

	from, err := historySources(home, nil)
	if err != nil {
		return err
	}

	// No profile has this name, so it stays unknown.
	profile, sessions := "?", ""

	for _, source := range from.List {
		if source.ID == bound.Profile {
			profile, sessions = strings.TrimPrefix(source.ID, "omp/"), source.Sessions
		}
	}

	return errors.Join(store.Set("profile", profile), store.Set("sessions", sessions))
}

// chosen is the ID of the profile chosen before, when its conversations are where
// they were then.
func (c historyCommands) chosen(before *history.Before) (string, error) {
	home, err := c.env.Source.Home()
	if err != nil {
		return "", err
	}

	from, err := historySources(home, nil)
	if err != nil {
		return "", err
	}

	for _, source := range from.List {
		if source.ID == "omp/"+before.Profile && source.Sessions == filepath.Clean(before.Sessions) {
			return source.ID, nil
		}
	}

	return "", nil
}

// rescue sees to it, before the history is deleted, that what the person left out and
// chose is in hep's own files. unkept and unbound are why those can't be read.
func (c historyCommands) rescue(
	ctx context.Context, dir string, kept *historyKept, bound *historyBound, unkept, unbound error,
) error {
	path, err := c.configPath()
	if err != nil {
		return err
	}

	_, usual, err := c.usual()
	if err != nil {
		return err
	}

	found, err := history.Exists(dir)
	if err != nil {
		return err
	}

	var before *history.Before
	if found {
		before, err = c.look(ctx, dir)
	}

	switch {
	case !found:
		kept.Lost = kept.Lost || unkept != nil // Nobody knows it any more.
		bound.Unknown = bound.Unknown || kept.Begun && bound.Config == ""
	case err == nil:
		kept.add(before.Projects, before.LeftSessions)
		kept.Lost, kept.Begun = false, true
	case bound.Config != "" && unkept == nil && !kept.Lost:
		// They have it.
	case errors.Is(err, credentials.ErrUnavailable), history.Busy(err), path != usual:
		// The key may be there for another command: deleting now would lose it all.
		kept.Off, kept.Lost = true, true

		return errors.Join(
			exit.With(exit.Blocked, fmt.Errorf("hep history is off, but not deleted: only the history knows "+
				"what you left out, and it can't be read now: %w; run `hep history off` again once it can. If its key is gone for "+
				"good, delete %s: hep then says what is lost", heldHistory(err), terminalText(dir))),
			c.locked(func() error { return c.keep(kept) }),
		)
	default:
		kept.Lost = true
	}

	if bound.Config != "" || !found && unbound == nil && !bound.Unknown {
		return nil
	}

	kept.Begun = true

	return c.bind(dir, path, before, bound)
}

// limit leaves the profiles to read: those named in history.yaml, else the one
// chosen with `hep history setup`, else all.
func (p *historyPolicy) limit(named []string, bound *historyBound) error {
	switch {
	case named == nil && bound.Unknown:
		return errors.New(
			"hep could not tell which omp profile you chose with `hep history setup`, and that one only " +
				"is to be read; name it under profiles, or write [all]",
		)
	case named == nil && bound.Profile != "" && len(p.sources.List) > 0 && !p.find(bound.Profile):
		return fmt.Errorf(
			"the profile %s, which you chose with `hep history setup`, is not there any more; name those to "+
				"read under profiles, or write [all]",
			terminalText(bound.Profile),
		)
	case named == nil && bound.Profile != "":
		named, p.chosen = []string{bound.Profile}, bound.Profile
	case named == nil, slices.Equal(named, []string{"all"}):
		return nil
	}

	// None of omp's is read then, whichever they are.
	if len(p.sources.List) == 0 {
		return nil
	}

	for i, id := range named {
		if !p.find(id) {
			return fmt.Errorf(
				"profiles, entry %d: hep finds no such profile; write one as omp/default, or [all] alone",
				i+1,
			)
		}
	}

	p.sources.List = slices.DeleteFunc(p.sources.List, func(source history.Source) bool {
		return !slices.Contains(named, source.ID)
	})
	p.sources.Sure = true

	return nil
}

// elsewhere is an error when this command has another data directory than the usual
// one, which has a history or what one goes by. Neither may be passed by, and
// deleting nothing here must not look like deleting that one.
func (c historyCommands) elsewhere() error {
	dir, err := c.dir()
	if err != nil {
		return err
	}

	usual, _, err := c.usual()
	if err != nil || dir == usual {
		return err
	}

	for _, there := range []string{filepath.Join(usual, "history.db"), usual + historyKeptFile, usual + historyBoundFile} {
		if _, err = os.Lstat(there); !errors.Is(err, fs.ErrNotExist) {
			return errHistoryElsewhere
		}
	}

	return nil
}

// boundNow is bound for a command that has no lock: while another one begins the
// history, one of the two files is there and the other is not yet.
func (c historyCommands) boundNow(path string) (*historyBound, error) {
	bound, err := c.bound(path)
	if !errors.Is(err, errHistoryLost) && (err != nil || !bound.Unknown || bound.Config != "") {
		return bound, err
	}

	if e := c.locked(func() error {
		bound, err = c.bound(path)

		return nil
	}); e != nil {
		return nil, e
	}

	return bound, err
}

// bound is what the history goes by. An agent's shell can have other variables
// than the person's, and must not get around what the person wrote or did: it is an
// error when it is off, when the history goes by another history.yaml than path, or
// when the person has a history.yaml or a history in the usual place and this
// command would pass it by.
func (c historyCommands) bound(path string) (*historyBound, error) {
	if err := c.elsewhere(); err != nil {
		return nil, err
	}

	dir, err := c.dir()
	if err != nil {
		return nil, err
	}

	_, usualPath, err := c.usual()
	if err != nil {
		return nil, err
	}

	kept, bound := &historyKept{}, &historyBound{}

	if err = readHistoryFile(dir+historyKeptFile, kept); err != nil {
		return nil, err
	}

	if kept.Off {
		return nil, errHistoryOff
	}

	if err = readHistoryFile(dir+historyBoundFile, bound); err != nil {
		return nil, err
	}

	if kept.Lost {
		return nil, errHistoryLost
	}

	found, err := history.Exists(dir)
	if err != nil {
		return nil, err
	}

	// Someone deleted the history, and what was left out with it.
	if !found && bound.Config != "" && !kept.Begun {
		return nil, errHistoryLost
	}

	// Or what it goes by, which could be the profile chosen before.
	bound.Unknown = bound.Unknown || !found && bound.Config == "" && kept.Begun

	if bound.Config != "" && bound.Config != path {
		return nil, errHistoryOther
	}

	if path != usualPath && !bound.Moved {
		if _, err = os.Lstat(usualPath); !errors.Is(err, fs.ErrNotExist) {
			return nil, errHistoryOther
		}
	}

	return bound, nil
}

// isProject reports whether the directory called names exists, or a conversation
// comes from there.
func (c historyCommands) isProject(names []string, sources history.Sources) bool {
	if c.isDirectory(names[0]) {
		return true
	}

	left := &history.Excluded{Projects: names, Disk: c.disk()}

	return slices.ContainsFunc(sources.List, func(source history.Source) bool {
		there, err := history.Survey(source)

		return err == nil && slices.ContainsFunc(there, func(s history.Session) bool {
			out, err := left.LeavesOutSession(s)

			return err == nil && out
		})
	})
}

var yamlType = regexp.MustCompile(` in type \S+`)

// readHistoryConfig reads history.yaml strictly. No file is no wish; anything
// that is not understood is an error.
func readHistoryConfig(path string) (*historyConfig, error) {
	settings := &historyConfig{}

	body, err := os.ReadFile(path) //nolint:gosec // G304: hep's own configuration file.
	if errors.Is(err, fs.ErrNotExist) {
		if _, err = os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return settings, nil
		}

		return nil, errors.New("it is a link that leads nowhere")
	}

	if err != nil {
		return nil, err
	}

	if len(bytes.TrimSpace(body)) == 0 {
		// An editor can leave it so for a moment.
		return nil, errors.New("it is empty; delete it, or write `enabled: true`")
	}

	decoder := yaml.NewDecoder(bytes.NewReader(body))
	decoder.KnownFields(true)

	if err = decoder.Decode(settings); err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New(yamlType.ReplaceAllString(strings.ReplaceAll(err.Error(), "field ", "key "), ""))
	}

	if err == nil && !errors.Is(decoder.Decode(&yaml.Node{}), io.EOF) {
		return nil, errors.New("it has more than one document")
	}

	var document yaml.Node
	if err = yaml.Unmarshal(body, &document); err != nil {
		return nil, errors.New("it is no YAML")
	}

	// YAML leaves such an entry out without a word.
	if line := lineWithoutValue(&document); line > 0 {
		return nil, fmt.Errorf("line %d has no value; write ~ alone as ~/, and an empty list as []", line)
	}

	known := strings.Join(historyHarnesses, ", ")

	if settings.Profiles != nil && len(settings.Profiles) == 0 {
		return nil, errors.New("profiles is empty; name those to read, or write [all]")
	}

	for _, name := range settings.Harnesses.Exclude {
		if !slices.Contains(historyHarnesses, name) {
			return nil, errors.New("harnesses.exclude names a harness hep doesn't know; it knows " + known)
		}
	}

	for _, group := range settings.LinkedProfiles {
		if len(group) < 2 {
			return nil, errors.New("linked_profiles: a group links two profiles or more")
		}

		for _, id := range group {
			harness, profile, _ := strings.Cut(id, "/")
			if !slices.Contains(historyHarnesses, harness) || profile == "" {
				return nil, errors.New(
					"linked_profiles: write a profile as harness/profile, such as omp/default; the harnesses are " +
						known,
				)
			}
		}
	}

	return settings, nil
}

// lineWithoutValue is the first line that YAML reads as null; 0 for none.
func lineWithoutValue(node *yaml.Node) int {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return node.Line
	}

	for _, below := range node.Content {
		if line := lineWithoutValue(below); line > 0 {
			return line
		}
	}

	return 0
}

// historySources are the profiles hep reads: all of omp's below ~/.omp. They do
// not depend on the caller's environment, which the background process does not
// have.
func historySources(home string, excluded []string) (history.Sources, error) {
	if slices.Contains(excluded, "omp") {
		return history.Sources{Sure: true}, nil
	}

	plain := config.Source{"HOME": home}

	profiles, err := gateway.OMPProfiles(plain, home)
	if err != nil {
		return history.Sources{}, exit.With(exit.Blocked, fmt.Errorf("omp's profiles can't be read: %w", err))
	}

	var sources history.Sources

	for _, profile := range profiles {
		agent, err := gateway.OMPAgentDir(plain, home, profile)
		if err != nil {
			return history.Sources{}, err
		}

		sources.List = append(
			sources.List,
			history.Source{ID: "omp/" + profile, Sessions: filepath.Join(agent, "sessions")},
		)
	}

	// Without the directory of the profiles, a missing one says nothing.
	_, err = os.Stat(filepath.Join(home, ".omp", "profiles"))
	sources.Sure = err == nil

	return sources, nil
}

// some reports whether there is any conversation to read.
func (p *historyPolicy) some() bool {
	return slices.ContainsFunc(p.sources.List, func(source history.Source) bool {
		info, err := os.Stat(source.Sessions)

		return err == nil && info.IsDir()
	})
}

// historyCaller is who asks, as the environment of the command says. Any program
// of the person's can say something else: this keeps profiles apart by accident,
// not against an attack.
type historyCaller struct {
	// Inside are the profiles of the harnesses the command runs in; one harness
	// can run inside another.
	Inside []string `json:"inside,omitempty"`
	// Person is a terminal outside any harness.
	Person bool `json:"person,omitempty"`
	// Profile is the one --profile names.
	Profile string `json:"profile,omitempty"`
}

func (c historyCommands) caller(profile string) historyCaller {
	source := c.env.Source
	caller := historyCaller{Profile: profile}

	if profile != "" && !strings.Contains(profile, "/") {
		caller.Profile = "omp/" + profile
	}

	inside := func(harness, directory, usual string) {
		home, err := source.Home()
		if directory == "" || err == nil && filepath.Clean(directory) == filepath.Join(home, usual) {
			directory = "default"
		}

		caller.Inside = append(caller.Inside, harness+"/"+directory)
	}

	directory := source.Get("PI_CODING_AGENT_DIR")
	around := harnessesAround(source)

	// Pi does not say it runs the command: its directory, which omp sets too, is the only sign.
	if directory != "" && !slices.Contains(around, "omp") {
		inside("pi", directory, ".pi/agent")
	}

	for _, harness := range around {
		switch harness {
		case "omp":
			caller.Inside = append(caller.Inside, "omp/"+c.ompProfile(directory))
		case claudeCode:
			inside("claude", source.Get("CLAUDE_CONFIG_DIR"), ".claude")
		case "codex":
			inside("codex", source.Get("CODEX_HOME"), ".codex")
		case "gemini":
			inside("gemini", "", "")
		}
	}

	caller.Person = len(caller.Inside) == 0 && c.interactive()

	return caller
}

// harnessesAround are the IDs of the harnesses that say they run the command;
// one can run inside another.
func harnessesAround(source config.Source) []string {
	var around []string

	omp := source.Get("OMPCODE") != ""
	if omp {
		around = append(around, "omp")
	}

	// omp says CLAUDECODE too, for the programs that look for it.
	if source.Get("CLAUDE_CODE_SESSION_ID") != "" || source.Get("CLAUDECODE") != "" && !omp {
		around = append(around, claudeCode)
	}

	if source.Get("CODEX_THREAD_ID") != "" || source.Get("CODEX_SANDBOX") != "" {
		around = append(around, "codex")
	}

	if source.Get("GEMINI_CLI") != "" {
		around = append(around, "gemini")
	}

	return around
}

// ompProfile is the profile omp runs the command in: the one of its agent
// directory, or the one it names.
func (c historyCommands) ompProfile(directory string) string {
	source := c.env.Source

	if directory != "" {
		if home, err := source.Home(); err == nil {
			if sources, err := historySources(home, nil); err == nil {
				for _, s := range sources.List {
					if filepath.Dir(s.Sessions) == filepath.Clean(directory) {
						return strings.TrimPrefix(s.ID, "omp/")
					}
				}
			}
		}

		return directory // one hep does not read
	}

	for _, name := range []string{"OMP_PROFILE", "PI_PROFILE"} {
		if profile := source.Get(name); profile != "" {
			return profile
		}
	}

	return gateway.DefaultOMPProfile
}

// visible are the profiles the caller sees; nil is all of them.
func (p *historyPolicy) visible(caller historyCaller) ([]string, error) {
	var seen []string

	for i, id := range caller.Inside {
		mine := []string{id}

		for _, group := range p.links {
			if slices.Contains(group, id) {
				mine = append(mine, group...)
			}
		}

		if i == 0 {
			seen = mine
		} else {
			// A harness inside another sees what both do.
			seen = slices.DeleteFunc(seen, func(id string) bool { return !slices.Contains(mine, id) })
		}
	}

	known := func(id string) bool { return p.find(id) }

	switch {
	case caller.Profile != "" && len(caller.Inside) > 0 && !slices.Contains(seen, caller.Profile):
		return nil, exit.New(
			exit.Blocked,
			"--profile names a profile that this one doesn't see; a person can link them "+
				"under linked_profiles in history.yaml",
		)
	case caller.Profile != "" && !known(caller.Profile):
		return nil, exit.New(exit.NotFound, "--profile names a profile that hep history doesn't read")
	case caller.Profile != "":
		return []string{caller.Profile}, nil
	case caller.Person:
		return nil, nil
	case len(caller.Inside) == 0:
		return nil, exit.New(
			exit.Usage,
			"hep can't tell which profile this is for: it runs in no harness it knows and in no "+
				"terminal; name one with --profile",
		)
	}

	slices.Sort(seen)
	seen = slices.Compact(seen)

	if !slices.ContainsFunc(seen, known) {
		return nil, exit.New(exit.Blocked, "hep history doesn't read the profile this runs in ("+
			terminalText(
				strings.Join(caller.Inside, ", "),
			)+"), and shows it no other. A person can add it under profiles, or link it, in history.yaml")
	}

	return seen, nil
}

func (p *historyPolicy) find(id string) bool {
	return slices.ContainsFunc(p.sources.List, func(source history.Source) bool { return source.ID == id })
}
