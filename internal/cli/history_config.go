package cli

import (
	"bytes"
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
}

// historyKept is what outlives `hep history off`: that it is off, and what the
// person had left out with `hep history forget`.
type historyKept struct {
	Off      bool     `json:"off"`
	Projects []string `json:"projects,omitempty"`
	Sessions []string `json:"sessions,omitempty"`
}

func (c historyCommands) configPath() (string, error) {
	dir, err := c.env.Source.Dir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "history.yaml"), nil
}

func (c historyCommands) keptPath() (string, error) {
	dir, err := c.dir()

	return dir + "-off.json", err
}

func (c historyCommands) kept() (*historyKept, error) {
	path, err := c.keptPath()
	if err != nil {
		return nil, err
	}

	kept := &historyKept{}

	body, err := os.ReadFile(path) //nolint:gosec // G304: hep's own file.
	if errors.Is(err, fs.ErrNotExist) {
		return kept, nil
	}

	if err == nil && sonic.Unmarshal(body, kept) != nil {
		err = errors.New("it is not what hep wrote")
	}

	if err != nil {
		return nil, exit.With(exit.Blocked, fmt.Errorf("hep history reads nothing: %s, which says whether it is off, "+
			"can't be read: %w", terminalText(path), err))
	}

	return kept, nil
}

func (c historyCommands) keep(kept *historyKept) error {
	path, err := c.keptPath()
	if err != nil {
		return err
	}

	body, err := sonic.Marshal(kept)
	if err != nil {
		return err
	}

	return gateway.WritePrivate(path, body)
}

var (
	errHistoryOff = exit.New(exit.Blocked,
		"hep history is off, and no search turns it on; a person does, in a terminal, with `hep history on`")
	errHistoryDisabled = exit.New(exit.Blocked, "hep history is off: history.yaml says enabled: false")
)

// policy is the one check of whether anything may be read: every command, and
// the background process before every answer and every reading, starts here. An
// error means nothing is read.
func (c historyCommands) policy() (*historyPolicy, error) {
	kept, err := c.kept()
	if err != nil {
		return nil, err
	}

	if kept.Off {
		return nil, errHistoryOff
	}

	path, err := c.configPath()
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

		policy.left = append(policy.left, names)
	}

	policy.sources, err = historySources(home, settings.Harnesses.Exclude)

	return policy, err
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

	decoder := yaml.NewDecoder(bytes.NewReader(body))
	decoder.KnownFields(true)

	if err = decoder.Decode(settings); err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New(yamlType.ReplaceAllString(strings.ReplaceAll(err.Error(), "field ", "key "), ""))
	}

	if err == nil && !errors.Is(decoder.Decode(&yaml.Node{}), io.EOF) {
		return nil, errors.New("it has more than one document")
	}

	known := strings.Join(historyHarnesses, ", ")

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

	switch {
	case source.Get("OMPCODE") != "":
		caller.Inside = append(caller.Inside, "omp/"+c.ompProfile(directory))
	case directory != "":
		inside("pi", directory, ".pi/agent")
	}

	// omp says CLAUDECODE too, for the programs that look for it.
	if source.Get("CLAUDE_CODE_SESSION_ID") != "" || source.Get("CLAUDECODE") != "" && source.Get("OMPCODE") == "" {
		inside("claude", source.Get("CLAUDE_CONFIG_DIR"), ".claude")
	}

	if source.Get("CODEX_THREAD_ID") != "" || source.Get("CODEX_SANDBOX") != "" {
		inside("codex", source.Get("CODEX_HOME"), ".codex")
	}

	if source.Get("GEMINI_CLI") != "" {
		inside("gemini", "", "")
	}

	caller.Person = len(caller.Inside) == 0 && c.interactive()

	return caller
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
			)+"), and shows it no other; it reads omp's profiles below ~/.omp. A person can "+
			"link profiles in history.yaml")
	}

	return seen, nil
}

func (p *historyPolicy) find(id string) bool {
	return slices.ContainsFunc(p.sources.List, func(source history.Source) bool { return source.ID == id })
}
