package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// requirement is an agent or a skill another agent brings along.
type requirement struct {
	// Identity is who published it, when the Registry lists it and says.
	Identity *registry.Identity `json:"identity,omitempty"`
	// Advice is what a skill does, when the Registry lists it and says.
	Advice *registry.Advice `json:"advice,omitempty"`
	Kind   string           `json:"kind"`
	Name   string           `json:"name"`
	// Source is the repository, host/owner/repo.
	Source string `json:"source"`
	// paths are where agnthub would place a skill, one per directory.
	paths []string
	// installs is whether agnthub would place a skill, not use one that is there.
	installs bool
}

// appendRequired adds more to requires, each once: a plan repeats one for each
// tool.
func appendRequired(requires, more []requirement) []requirement {
	for _, next := range more {
		i := slices.IndexFunc(requires, func(r requirement) bool {
			return r.Kind == next.Kind && r.Name == next.Name && r.Source == next.Source
		})
		if i < 0 {
			requires = append(requires, next)
		} else {
			requires[i].installs = requires[i].installs || next.installs
			requires[i].paths = append(requires[i].paths, next.paths...)
		}
	}

	return requires
}

// requiredTwice says for each skill agent a brings along that the run also
// installs, by name and to the same place, from another repository: whichever
// comes second would find the other's.
func (a registryAction) requiredTwice(actions []registryAction) []string {
	var twice []string

	for _, needs := range a.requires {
		for _, skill := range actions {
			if skill.Kind != registry.KindSkill || skill.Name != needs.Name ||
				registry.SameRepo(skill.Repo, needs.Source) {
				continue
			}

			if slices.ContainsFunc(skill.placements(), func(harness string) bool {
				return slices.ContainsFunc(needs.paths, func(path string) bool {
					return registry.SamePlace(path, skill.place(harness))
				})
			}) {
				twice = append(twice, "agent "+a.Name+" requires skill "+needs.Name+" from "+needs.Source+
					", and this run installs the one from "+skill.Repo+" to the same place")
			}
		}
	}

	return twice
}

// requiredRepo is the repository (host/owner/repo) source, a git URL at the
// Registry as agnthub shows it, stands for.
func (r *gatewayRun) requiredRepo(source string) string {
	bare := func(url string) string {
		if _, rest, ok := strings.Cut(url, "://"); ok {
			return rest
		}

		return url
	}

	source, _, _ = strings.Cut(bare(source), "#")

	return registry.Printable(strings.TrimSuffix(strings.TrimPrefix(source, bare(r.profile.RegistryGit)+"/"), ".git"))
}

// planRequired asks agnthub what each agent to install brings along, and the
// Registry who published that; it refuses what planAgents does.
func (s *artifactRun) planRequired(ctx context.Context, actions []registryAction) error {
	if !slices.ContainsFunc(
		actions,
		func(a registryAction) bool { return !a.Current && a.Kind == registry.KindAgent },
	) {
		return nil
	}

	tools, err := s.box.Ensure(ctx, true, true)
	if err != nil {
		return err
	}

	planErr := s.planAgents(ctx, tools, s.client.Credential, actions)
	listed := map[string][]registry.Entry{}

	for i := range actions {
		for j := range actions[i].requires {
			needs := &actions[i].requires[j]

			entries, ok := listed[needs.Kind]
			if !ok {
				if entries, err = s.listing(ctx, needs.Kind); err != nil {
					return errors.Join(planErr, err)
				}

				listed[needs.Kind] = entries
			}

			if at := slices.IndexFunc(entries, func(e registry.Entry) bool {
				return e.Name == needs.Name && registry.SameRepo(e.Repo, needs.Source)
			}); at >= 0 {
				needs.Identity, needs.Advice = entries[at].Identity, entries[at].Advice
			}
		}
	}

	return planErr
}

// announceRequired names what the action's agent brings along, who published it
// and what the Registry noticed.
func (s *artifactRun) announceRequired(a registryAction) error {
	w := indented{s.errOut()}

	for _, needs := range a.requires {
		if _, err := fmt.Fprintf(w, "requires %s %s from %s\n", needs.Kind, needs.Name, needs.Source); err != nil {
			return err
		}

		if err := showIdentity(
			indented{w},
			needs.Identity,
			needs.Advice,
			needs.Source,
			needs.Kind,
			needs.Name,
		); err != nil {
			return err
		}
	}

	return nil
}

// ---------------------------------------------------------------- one skill for the person and the project

// inProject says for each skill the run would newly install for the person that
// this project already has it: tools started here would then find both.
func (s *artifactRun) inProject(actions []registryAction) ([]string, error) {
	var names, twice []string

	for _, a := range actions {
		if a.Kind == registry.KindSkill && a.state() == stateNew {
			names = append(names, a.Name)
		}

		for _, needs := range a.requires {
			if needs.installs {
				names = append(names, needs.Name)
			}
		}
	}

	if len(names) == 0 {
		return nil, nil
	}

	user, err := s.userSkillDirs()
	if err != nil {
		return nil, err
	}

	slices.Sort(names)

	for _, name := range slices.Compact(names) {
		for _, dir := range gateway.ProjectSkillDirs(s.service.Cwd) {
			path := filepath.Join(dir, registry.SkillDir(name))

			// In the home directory these are the person's own.
			if !registry.Exists(path) || slices.ContainsFunc(user, func(own string) bool {
				return registry.SamePlace(filepath.Join(own, registry.SkillDir(name)), path)
			}) {
				continue
			}

			twice = append(twice, "this project already has the skill "+name+" ("+s.home(path)+"); installed for you "+
				"too, a tool such as Codex lists it twice")

			break
		}
	}

	return twice, nil
}

// forPerson says that skill name, about to go into the project, is already
// installed for the person; "" when it is not, or the project has it already.
func (r *gatewayRun) forPerson(name string) (string, error) {
	user, err := r.userSkillDirs()
	if err != nil {
		return "", err
	}

	if slices.ContainsFunc([]string{".agents", ".claude"}, func(dir string) bool {
		return registry.Exists(filepath.Join(r.service.Cwd, dir, "skills", registry.SkillDir(name)))
	}) {
		return "", nil
	}

	for _, dir := range user {
		if path := filepath.Join(dir, registry.SkillDir(name)); registry.Exists(path) {
			return "the skill " + name + " is already installed for you (" + r.home(
				path,
			) + "); in this project too, a " +
				"tool such as Codex lists it twice", nil
		}
	}

	return "", nil
}

// userSkillDirs are the directories any tool reads the person's skills from.
func (r *gatewayRun) userSkillDirs() ([]string, error) {
	shared, err := gateway.SharedSkills(r.env.Source)
	if err != nil {
		return nil, err
	}

	dirs := []string{shared}

	for _, harness := range gateway.Harnesses() {
		for _, dir := range gateway.UserSkillDirs(r.env.Source, harness.ID, "") {
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}

	return dirs, nil
}

// errTwice refuses what only a person at a terminal can agree to.
func errTwice(twice []string) error {
	return exit.New(
		exit.Blocked,
		strings.Join(twice, "\n")+"\nnothing was changed; remove the one that is there, or run "+
			"this in a terminal without --yes and confirm that you want both",
	)
}
