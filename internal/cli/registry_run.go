package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bytedance/sonic"
	"github.com/charmbracelet/x/ansi"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// registryAction is one picked entry and the harnesses it goes into.
type registryAction struct {
	registry.Entry
	// Source is the Registry's git URL of the entry's repository.
	Source string
	// Harnesses are the picked harnesses its tool installs into, and every
	// harness hep already installed it into: an upgrade moves them together.
	// Not one whose own skills directory hep installed it into is another
	// than this environment selects: the tool would place a second copy.
	Harnesses []string
	// own is where the skills CLI places a skill for each of Harnesses with a
	// skills directory of its own, and copyPath the shared copy the others
	// read; empty for an agent.
	own      map[string]string
	copyPath string
	// elsewhere are the skill's verified copies in own skills directories
	// this environment does not select, still at another commit.
	elsewhere []gateway.Package
	// doubles are the skill's copies hep placed in the own directory of a
	// harness that reads the shared copy too: they go once that is there.
	doubles []gateway.Package
	// requires are the agents and skills agnthub installs, or reuses, with an
	// agent.
	requires []requirement
	// freed are the files of the agents the run removes before it installs this
	// one: what is there now is no conflict.
	freed []string
	// err is why the run did not install it; done, that it did.
	err  error
	done bool
	// Current is whether every harness already has it, verified, at this
	// commit; outdated, whether one has it at another.
	Current, outdated bool
	// Shared is whether a skill has the shared copy (~/.agents/skills) its
	// harnesses read, and the ones with a skills directory of their own (own)
	// link to or copy. For one of those alone the
	// skills CLI copies it into that directory instead, unless hep already
	// placed a shared copy, which stays (the tool gets "universal") until the
	// skill is uninstalled.
	Shared bool
}

// pending reports whether the run has something to do for the action.
func (a registryAction) pending() bool { return !a.Current || len(a.doubles) > 0 }

// tool is the action's pinned tool.
func (a registryAction) tool(tools registry.Tools) string {
	if a.Kind == registry.KindAgent {
		return tools.Agnthub
	}

	return tools.Skills
}

// item reports whether p is a receipt of the action's entry (any harness).
func (a registryAction) item(p gateway.Package) bool {
	return p.Name == a.Name && p.Source == a.Source &&
		(p.Kind == a.Kind || a.Kind == registry.KindSkill && p.Kind == gateway.PackageSkillCopy)
}

// place is where the skills CLI places the action's skill for harness (""
// for its shared copy): the harness's own skills, else the copy the others
// read.
func (a registryAction) place(harness string) string {
	if own, ok := a.own[harness]; ok {
		return own
	}

	return a.copyPath
}

// is reports whether p is the action's receipt for harness ("" for a
// skill's copy): for a skill, the one for where the action places it, not for
// another directory's copy.
func (a registryAction) is(p gateway.Package, harness string) bool {
	kind := a.Kind
	if harness == "" {
		kind = gateway.PackageSkillCopy
	}

	if p.Kind != kind || p.Name != a.Name || p.Source != a.Source || p.Harness != harness {
		return false
	}

	if own, ok := a.own[harness]; ok {
		return registry.SamePlace(p.Path, own)
	}

	return kind != registry.KindSkill || p.Path == "" || p.Path == a.copyPath
}

// placements are the receipts the action leaves: one per harness, and a
// skill's shared copy.
func (a registryAction) placements() []string {
	if a.Shared {
		return append([]string{""}, a.Harnesses...)
	}

	return a.Harnesses
}

// runs are the harnesses of each of the action's tool runs: agnthub's, one per
// omp profile (registry.AgentRuns); the skills CLI's, one for the shared copy
// and its readers and links, then one for each harness that takes no links
// (gateway.OwnSkills.Copies): in one run every harness would get a copy, and
// others that read Claude Code's skills too would find a second one there.
func (a registryAction) runs() [][]string {
	if a.Kind == registry.KindAgent {
		return registry.AgentRuns(a.Harnesses)
	}

	if !a.Shared {
		return [][]string{a.Harnesses}
	}

	runs := [][]string{nil}

	for _, harness := range a.Harnesses {
		if own, _ := gateway.LookupOwnSkills(harness); own.Copies && a.own[harness] != "" {
			runs = append(runs, []string{harness})
		} else {
			runs[0] = append(runs[0], harness)
		}
	}

	return runs
}

// args are the arguments of the action's tool run number i, for harnesses.
func (a registryAction) args(i int, harnesses []string) []string {
	if a.Kind == registry.KindAgent {
		return registry.AddAgentArgs(a.Source, a.Commit, a.Name, harnesses)
	}

	var agents []string

	// Every omp profile has the same agent.
	shared := a.Shared && i == 0

	for _, harness := range harnesses {
		own := a.own[harness] != ""
		if agent := registry.SkillAgent(harness, own); !slices.Contains(agents, agent) {
			agents = append(agents, agent)
		}

		shared = shared && own
	}

	if shared {
		agents = append(agents, registry.UniversalAgent)
	}

	return registry.AddSkillArgs(a.Source, a.Commit, a.Name, agents)
}

// artifactPick is an entry and the harnesses picked for it, besides the ones
// hep already installed it into.
type artifactPick struct {
	registry.Entry
	selected []gateway.Detected
}

// registryActions pairs each picked entry with the selected harnesses its
// tool installs into and the ones hep already installed it into, noting the
// ones already installed at that commit.
func (r *gatewayRun) registryActions(picked []artifactPick) ([]registryAction, error) {
	recorded, err := r.registryPackages()
	if err != nil {
		return nil, err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return nil, err
	}

	actions := make([]registryAction, 0, len(picked))

	for _, e := range picked {
		source, ok := registry.GitURL(r.profile.RegistryGit, e.Source)
		if !ok {
			return nil, exit.New(exit.Blocked, fmt.Sprintf("%s %s comes from a source hep cannot fetch through "+
				"the Registry (%q)", e.Kind, e.Name, e.Source))
		}

		action := registryAction{Entry: e.Entry, Source: source}
		if err := r.actionHarnesses(&action, e.selected, recorded, skills); err != nil {
			return nil, err
		}

		if len(action.Harnesses) == 0 {
			continue
		}

		alone := len(action.Harnesses) == 1 && action.own[action.Harnesses[0]] != ""
		action.Shared = e.Kind == registry.KindSkill && (!alone ||
			slices.ContainsFunc(recorded, func(p gateway.Package) bool { return action.is(p, "") }))
		action.Current = true
		action.outdated = slices.ContainsFunc(recorded, func(p gateway.Package) bool {
			return action.item(p) && !p.Pending && p.Commit != e.Commit
		})

		for _, harness := range action.placements() {
			action.Current = action.Current && slices.ContainsFunc(recorded, func(p gateway.Package) bool {
				return action.is(p, harness) && p.Commit == e.Commit && !p.Pending
			})
		}

		actions = append(actions, action)
	}

	// Two picks with one destination would overwrite each other.
	for i, a := range actions {
		for _, b := range actions[i+1:] {
			if a.Kind == b.Kind && strings.EqualFold(a.Name, b.Name) {
				return nil, exit.New(exit.Usage, fmt.Sprintf("%s and %s would install to the same place; pick one",
					a.Label(), b.Label()))
			}
		}
	}

	return actions, nil
}

// actionHarnesses sets the action's harnesses and where it places a skill for
// them.
func (r *gatewayRun) actionHarnesses(
	action *registryAction,
	selected []gateway.Detected,
	recorded []gateway.Package,
	skills map[string]registry.SkillLockEntry,
) error {
	skill := action.Kind == registry.KindSkill
	ownSkills := func(harness string) bool { return skill && registry.HasOwnSkills(r.env.Source, harness) }

	if skill {
		var err error
		if action.copyPath, err = registry.SkillCopy(r.env.Source, action.Name); err != nil {
			return err
		}

		action.own = map[string]string{}
	}

	for _, d := range selected {
		if !registry.Supports(action.Kind, d.ID) {
			continue
		}

		if ownSkills(d.ID) {
			own, err := registry.OwnSkill(r.env.Source, d.ID, action.Name)
			if err != nil {
				return err
			}

			action.own[d.ID] = own
		}

		action.Harnesses = append(action.Harnesses, d.Target())
	}

	for _, p := range recorded {
		if !action.item(p) || p.Harness == "" {
			continue
		}

		if ownSkills(p.Harness) {
			// No directory (its variable is not a path hep can use) is not
			// the recorded one either.
			own, err := registry.OwnSkill(r.env.Source, p.Harness, action.Name)
			if err != nil || !registry.SamePlace(p.Path, own) {
				if !p.Pending && p.Hash != "" && p.Commit != action.Commit && registry.Exists(p.Path) {
					action.elsewhere = append(action.elsewhere, p)
				}

				continue
			}

			action.own[p.Harness] = own
		} else if skill && r.isDouble(p, recorded, skills) {
			action.doubles = append(action.doubles, p)
		}

		if !slices.Contains(action.Harnesses, p.Harness) {
			action.Harnesses = append(action.Harnesses, p.Harness)
		}
	}

	return nil
}

// isDouble reports whether receipt p is of a skill in the own directory of a
// harness that reads the shared copy too, and still what hep placed there (or
// gone). One the person changed is theirs to remove.
func (r *gatewayRun) isDouble(
	p gateway.Package,
	recorded []gateway.Package,
	skills map[string]registry.SkillLockEntry,
) bool {
	if p.Kind != registry.KindSkill || !r.ownPlaced(p) || registry.HasOwnSkills(r.env.Source, p.Harness) {
		return false
	}

	copyPath, err := registry.SkillCopy(r.env.Source, p.Name)

	return err == nil && (!registry.Exists(p.Path) ||
		ownsPlacement(p, p.Path, copyPath, verifiedCopyHash(recorded, p.Name, p.Source), skills))
}

// registryConflicts refuses, before anything changes, to install over what
// hep cannot prove it owns: a name the tools' locks have from another
// source or from an install outside hep, and an existing skill copy or
// harness's own skill hep did not place (or that changed since).
func (r *gatewayRun) registryConflicts(actions []registryAction) error {
	agents, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return err
	}

	recorded, err := r.registryPackages()
	if err != nil {
		return err
	}

	var conflicts []string

	for _, a := range actions {
		if a.Current {
			continue
		}

		ours := slices.ContainsFunc(recorded, a.item)

		if a.Kind == registry.KindAgent {
			for _, locked := range agents.Agents {
				switch {
				case locked.Agent != a.Name:
				case locked.Key() != registry.AgentKey(a.Source, a.Name):
					conflicts = append(conflicts, "agent "+a.Name+" is installed from "+
						registry.Printable(locked.Source.Locator)+" (agnthub's lock)")
				case !ours:
					conflicts = append(conflicts, "agent "+a.Name+" is installed from the Registry outside hep")
				}
			}

			continue
		}

		conflicts = append(conflicts, r.skillConflicts(a, skills, recorded, ours)...)
	}

	if len(conflicts) > 0 {
		return exit.New(exit.Conflict, "hep installs only where it owns what is there; nothing was changed:\n  "+
			strings.Join(conflicts, "\n  "))
	}

	return nil
}

func (r *gatewayRun) skillConflicts(
	a registryAction,
	skills map[string]registry.SkillLockEntry,
	recorded []gateway.Package,
	ours bool,
) []string {
	var conflicts []string

	if entry, ok := skills[a.Name]; ok {
		switch {
		case entry.SourceURL != a.Source:
			conflicts = append(conflicts, "skill "+a.Name+" is installed from "+registry.Printable(entry.SourceURL)+
				" (the skills CLI's lock)")
		case !ours:
			conflicts = append(conflicts, "skill "+a.Name+" is installed from the Registry outside hep")
		}
	}

	copyPath, copyHash := a.copyPath, verifiedCopyHash(recorded, a.Name, a.Source)

	receipt := findPackage(recorded, func(p gateway.Package) bool { return a.is(p, "") })
	// Through a ~/.claude/skills linked to ~/.agents/skills, Claude Code's
	// own copy hep placed is the shared one.
	if receipt == nil {
		receipt = findPackage(recorded, func(p gateway.Package) bool {
			return r.ownPlaced(p) && a.item(p) && registry.Aliases(p.Path, copyPath)
		})
	}

	if registry.Exists(copyPath) &&
		(receipt == nil || !ownsPlacement(*receipt, copyPath, copyPath, copyHash, skills)) {
		conflicts = append(conflicts, notOurs(copyPath, receipt))
	}

	for _, harness := range a.Harnesses {
		own, ok := a.own[harness]
		if !ok || !registry.Exists(own) {
			continue
		}

		placed := findPackage(recorded, func(p gateway.Package) bool { return a.is(p, harness) })

		ours := placed != nil && ownsPlacement(*placed, own, copyPath, copyHash, skills) ||
			placed == nil && slices.ContainsFunc(recorded, func(p gateway.Package) bool {
				return a.item(p) && p.Harness == harness && movedTo(p, own, copyPath)
			})
		if !ours {
			conflicts = append(conflicts, notOurs(own, placed))
		}
	}

	return conflicts
}

// ownsPlacement reports whether path is still what receipt p placed: for a
// verified one, ownsSkillPlacement; for a pending one, a link to the copy,
// what an earlier verified receipt placed (previousSkillStands) or what its
// run shows it placed (pendingSkillPlaced). copyHash is verifiedCopyHash.
func ownsPlacement(
	p gateway.Package,
	path, copyPath, copyHash string,
	skills map[string]registry.SkillLockEntry,
) bool {
	if p.Pending {
		p.Path = path

		return registry.LinksTo(path, copyPath) || previousSkillStands(p, copyPath) ||
			pendingSkillPlaced(p, copyPath, skills)
	}

	return ownsSkillPlacement(path, copyPath, p.Hash, copyHash)
}

// notOurs is why hep will not install over path: a run of hep's that did
// not finish there (receipt pending) left what hep cannot tell is its own,
// such as a copy the skills CLI stopped writing before its lock named it.
func notOurs(path string, receipt *gateway.Package) string {
	if receipt != nil && receipt.Pending {
		return path + " is left from hep's install that did not finish, and nothing shows it is what that " +
			"install placed; remove it if you did not put it there, and re-run"
	}

	return path + " exists and is not what hep installed"
}

// agnthubPlan is what `agnthub add --diff --json` plans.
type agnthubPlan struct {
	Status string `json:"status"`
	Items  []struct {
		Agent   string                `json:"agent"`
		Harness string                `json:"harness"`
		Path    string                `json:"path"`
		Action  string                `json:"action"`
		Reason  string                `json:"reason"`
		Origin  string                `json:"origin"`
		Source  registry.LockedSource `json:"source"`
	} `json:"items"`
	Skills []registry.SkillDependency `json:"skills"`
}

// planAgents asks agnthub what each pending agent install would write, notes in
// the action what the agent requires, and refuses, before anything changes, a plan agnthub refuses, one that
// changes a file hep did not place (or that changed since), or a skill it
// would install where something already is.
func (r *gatewayRun) planAgents(
	ctx context.Context,
	tools registry.Tools,
	credential registry.Credential,
	actions []registryAction,
) error {
	recorded, err := r.registryPackages()
	if err != nil {
		return err
	}

	// The installer agnthub plans with: its plan's commands come from it.
	installer, err := registry.ReadSkillInstaller(r.env.Source)
	if err != nil {
		return err
	}

	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return err
	}

	var conflicts []string

	for i := range actions {
		a := &actions[i]
		if a.Current || a.Kind != registry.KindAgent {
			continue
		}

		a.requires = nil

		for _, run := range registry.AgentRuns(a.Harnesses) {
			found, requires, err := r.planAgentRun(ctx, tools, credential, *a, run, recorded, installer, lock)
			if err != nil {
				return err
			}

			conflicts = append(conflicts, found...)
			a.requires = appendRequired(a.requires, requires)
		}

		conflicts = append(conflicts, a.requiredTwice(actions)...)
	}

	// Each harness's plan row repeats a dependency.
	conflicts = slices.Compact(conflicts)

	if len(conflicts) > 0 {
		return exit.New(exit.Conflict, "hep installs only where it owns what is there; nothing was changed:\n  "+
			strings.Join(conflicts, "\n  "))
	}

	return nil
}

// planAgentRun is planAgents's check of one agnthub run of a (harnesses), and
// what a requires there.
func (r *gatewayRun) planAgentRun(
	ctx context.Context,
	tools registry.Tools,
	credential registry.Credential,
	a registryAction,
	harnesses []string,
	recorded []gateway.Package,
	installer gateway.SkillInstaller,
	lock *registry.AgnthubLock,
) (conflicts []string, requires []requirement, err error) {
	env, err := r.registryEnv(ctx, credential)
	if err != nil {
		return nil, nil, err
	}

	output, runErr := r.toolCommand(ctx, tools.Agnthub, registry.PlanArgs(a.Source, a.Commit, a.Name, harnesses),
		env, true)

	var plan agnthubPlan
	if err = sonic.Unmarshal(output, &plan); err != nil {
		return nil, nil, fmt.Errorf("agnthub could not plan agent %s: %w", a.Name, errors.Join(runErr, err))
	}

	freed := false

	for _, item := range plan.Items {
		path := registry.Printable(item.Path)

		switch {
		case slices.Contains(a.freed, item.Path):
			freed = true
		case item.Reason != "":
			conflicts = append(conflicts, path+": "+registry.Printable(item.Reason))
		case item.Action == "create":
		default:
			if !r.ownsAgentFile(a, item.Path, recorded, lock) {
				conflicts = append(conflicts, path+" exists and is not what hep installed")
			}
		}
	}

	for _, item := range plan.Items {
		if item.Origin == "direct" {
			continue
		}

		requires = append(requires, requirement{
			Kind: registry.KindAgent, Name: registry.Printable(item.Agent), Source: r.requiredRepo(item.Source.Locator),
		})

		if !item.Source.FromRegistry(r.profile.RegistryGit) {
			conflicts = append(conflicts, "agent "+a.Name+" requires agent "+registry.Printable(item.Agent)+
				" from "+registry.Printable(item.Source.Locator)+", not a Registry URL")
		}
	}

	for _, skill := range plan.Skills {
		needs := requirement{
			Kind: registry.KindSkill, Name: registry.Printable(skill.Skill), Source: r.requiredRepo(skill.Source),
			installs: skill.Decision == "install",
		}
		if needs.installs {
			needs.paths = []string{skill.Path}
		}

		requires = append(requires, needs)

		if needs.installs && registry.OwnSkills(needs.Source) {
			conflicts = append(conflicts, "agent "+a.Name+" requires "+needs.Name+", one of hepos's own skills, which "+
				"come with the hepos plugin")
		}

		if !skill.FromRegistry(installer, r.profile.RegistryGit) {
			conflicts = append(conflicts, "agent "+a.Name+" requires skill "+registry.Printable(skill.Skill)+
				" from "+registry.Printable(skill.Source)+", not a Registry URL")
		}

		if skill.Decision == "install" && registry.Exists(skill.Path) {
			conflicts = append(conflicts, registry.Printable(skill.Path)+" exists and is not agnthub's")
		}
	}

	if plan.Status == "refused" && len(conflicts) == 0 && !freed {
		conflicts = append(conflicts, "agnthub refuses to install agent "+a.Name)
	}

	return conflicts, requires, nil
}

// ownsAgentFile reports whether the agent file at path is what a receipt of
// a's agent placed: a verified one's file with its digest, a pending one's
// earlier verified receipt's, or the file agnthub's lock records for the
// agent at the pending commit, with that digest (its run stopped after
// agnthub installed it).
func (r *gatewayRun) ownsAgentFile(
	a registryAction,
	path string,
	recorded []gateway.Package,
	lock *registry.AgnthubLock,
) bool {
	digest, err := registry.FileDigest(path)
	if err != nil {
		return false
	}

	return slices.ContainsFunc(recorded, func(p gateway.Package) bool {
		switch {
		case !a.item(p):
			return false
		case !p.Pending:
			return p.Path == path && p.Hash == digest
		case p.Previous != nil && p.Previous.Path == path && p.Previous.Hash == digest:
			return true
		}

		locked := lock.Agent(registry.AgentKey(p.Source, p.Name))
		if locked == nil || locked.Source.Revision != p.Commit {
			return false
		}

		artifact, err := locked.Artifact(r.env.Source, p.Harness)

		return err == nil && artifact != nil && artifact.Path == path && artifact.Digest == digest
	})
}

// installSnapshot is the tools' locks before a run, to tell what it added.
type installSnapshot struct {
	agents *registry.AgnthubLock
	skills map[string]registry.SkillLockEntry
}

func (r *gatewayRun) snapshot() (installSnapshot, error) {
	agents, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return installSnapshot{}, err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)

	return installSnapshot{agents: agents, skills: skills}, err
}

// registryEnv is the tools' environment for one run, with the credential
// as git's bearer to the Registry: a token is minted per run, so each run
// starts with one valid for at least 11 minutes.
func (r *gatewayRun) registryEnv(ctx context.Context, credential registry.Credential) ([]string, error) {
	bearer, err := credential(ctx, nil)
	if err != nil {
		return nil, err
	}

	return registry.Env(r.env.Source, r.profile.RegistryGit, bearer), nil
}

// runInstallActions runs the pinned tools for each pending action, noting in it
// how that went, and then removes the copies the shared one makes second ones.
// The first failure ends the run.
func (r *gatewayRun) runInstallActions(
	ctx context.Context,
	tools registry.Tools,
	credential registry.Credential,
	actions []registryAction,
) error {
	err := r.runActions(ctx, tools, credential, actions)

	return errors.Join(err, r.joinRecorded())
}

// joinRecorded joins the agents' skills hep recorded in two directories.
func (r *gatewayRun) joinRecorded() error {
	packages, err := r.registryPackages()
	if err != nil || len(r.dependencyPairs(packages)) == 0 {
		return err
	}

	packages, err = r.joinDependencies(packages, nil)

	return errors.Join(err, r.recordPackages(packages))
}

func (r *gatewayRun) runActions(
	ctx context.Context,
	tools registry.Tools,
	credential registry.Credential,
	actions []registryAction,
) error {
	packages, err := r.registryPackages()
	if err != nil {
		return err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return err
	}

	packages = settleTrees(packages, skills)

	for i := range actions {
		action := &actions[i]

		if !action.Current {
			if packages, action.err = r.installAction(ctx, tools, credential, *action, packages); action.err != nil {
				return action.err
			}
		}

		if packages, action.err = r.removeDoubles(*action, packages); action.err != nil {
			return action.err
		}

		action.done = action.pending()
	}

	return nil
}

func (r *gatewayRun) recordPackages(packages []gateway.Package) error {
	return r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID, packages)
}

// removeDoubles removes the action's doubles, now that the shared copy is
// there, and returns the receipts left.
func (r *gatewayRun) removeDoubles(action registryAction, packages []gateway.Package) ([]gateway.Package, error) {
	if len(action.doubles) == 0 {
		return packages, nil
	}

	gone, notFound, kept := r.removeSkill(
		registryRemoval{Package: action.doubles[0], Receipts: action.doubles},
		packages,
	)
	for _, why := range kept {
		fmt.Fprintln(r.errOut(), "hep: "+why)
	}

	packages = slices.DeleteFunc(packages, func(p gateway.Package) bool {
		return slices.Contains(gone, p) || slices.Contains(notFound, p)
	})

	return packages, r.recordPackages(packages)
}

// installAction runs the pinned tool for action and returns the receipts. Each
// receipt is recorded as pending before its tool runs, then as installed only
// once hep verified what the tool placed; the agents and skills agnthub newly
// installed are recorded as dependencies, also after a failed run; anything new
// in the tools' locks that did not come from the Registry fails the install and
// is removed.
func (r *gatewayRun) installAction(
	ctx context.Context,
	tools registry.Tools,
	credential registry.Credential,
	action registryAction,
	packages []gateway.Package,
) ([]gateway.Package, error) {
	env, err := r.registryEnv(ctx, credential)
	if err != nil {
		return nil, err
	}

	before, err := r.snapshot()
	if err != nil {
		return nil, err
	}

	// The verified receipts of an earlier commit come back for any
	// placement this run does not verify, so a failed upgrade stays
	// removable, and each stays in its pending receipt meanwhile, so one
	// that stops before its tool changed anything does too; one at this
	// commit stays as it is meanwhile, so a run that stops leaves its
	// evidence.
	var previous []gateway.Package

	// The skill's tree at this commit, if known: the evidence a pending
	// placement's tree is the run's. Without it a lock entry the run
	// writes is, but not one that is already there.
	var tree string

	if action.Kind == registry.KindSkill {
		if known := findPackage(packages, func(p gateway.Package) bool {
			return action.item(p) && p.Commit == action.Commit && p.Hash != "" && p.Hash != gateway.UnprovenTree
		}); known != nil {
			tree = known.Hash
		} else if entry := before.skills[action.Name]; entry.SourceURL == action.Source &&
			entry.Commit == action.Commit {
			tree = gateway.UnprovenTree
		}
	}

	for _, harness := range action.placements() {
		pending := gateway.Package{
			Kind: action.Kind, Name: action.Name, Harness: harness, Source: action.Source, Commit: action.Commit,
			Hash: tree, Pending: true,
		}

		if old := findPackage(packages, func(p gateway.Package) bool { return action.is(p, harness) }); old != nil {
			switch {
			case !old.Pending && old.Commit == action.Commit:
				continue
			case !old.Pending:
				verified := *old
				previous = append(previous, verified)
				pending.Previous = &verified
			default:
				pending.Previous = old.Previous
			}
		}

		packages = slices.DeleteFunc(packages, func(p gateway.Package) bool { return action.is(p, harness) })

		if harness == "" {
			pending.Kind = gateway.PackageSkillCopy
		}

		// Where the skills CLI places it, so uninstall finds what a run
		// that stopped before hep verified it left there.
		pending.Path = action.place(harness)

		packages = append(packages, pending)
	}

	if err = r.recordPackages(packages); err != nil {
		return nil, err
	}

	var (
		toolErr, credentialErr error
		failed                 []string
	)

	runs := action.runs()
	for i, run := range runs {
		// Each further run (another omp profile) gets a credential checked
		// anew: hep's sign-in can change between runs. When it fails, the
		// runs that already wrote are still verified and recorded, and
		// what runs after (removing what did not come from the Registry)
		// keeps hep's git settings, with no bearer.
		if i > 0 {
			if action.Kind == registry.KindSkill {
				if packages, tree, err = r.proveSharedCopy(action, packages); err != nil {
					return nil, err
				}
			}

			if env, credentialErr = r.registryEnv(ctx, credential); credentialErr != nil {
				env = registry.Env(r.env.Source, r.profile.RegistryGit, nil)

				for _, rest := range runs[i:] {
					failed = append(failed, rest...)
				}

				break
			}
		}

		runErr := r.runTool(ctx, action.tool(tools), action.args(i, run), env)
		if runErr == nil {
			continue
		}

		toolErr, failed = errors.Join(toolErr, runErr), append(failed, run...)

		// A skill's further runs would write the lock entry that proves this one.
		if action.Kind == registry.KindSkill {
			failed = action.Harnesses

			break
		}
	}

	var missing []string
	if packages, missing, err = r.verifyInstall(action, packages, before.agents, failed, tree); err != nil {
		return nil, err
	}

	for _, old := range previous {
		i := slices.IndexFunc(packages, func(p gateway.Package) bool { return action.is(p, old.Harness) })

		switch {
		case i < 0:
			packages = append(packages, old)
		case packages[i].Pending:
			packages[i] = old
		}
	}

	after, err := r.snapshot()
	if err != nil {
		return nil, err
	}

	packages = addDependencies(packages, before.agents, after.agents)

	foreign := r.foreignEntries(action, before, after)
	if len(foreign.describe()) > 0 {
		packages = r.removeForeign(ctx, tools, env, foreign, packages)
	}

	if err = r.recordPackages(packages); err != nil {
		return nil, err
	}

	switch {
	case len(foreign.describe()) > 0:
		return nil, exit.New(exit.Blocked, fmt.Sprintf("%s %s: the tools installed what did not come from the "+
			"Registry; hep removed it where it could:\n  %s", action.Kind, action.Name,
			strings.Join(foreign.describe(), "\n  ")))
	case credentialErr != nil:
		return nil, errors.Join(credentialErr, toolErr)
	case toolErr != nil:
		return nil, fmt.Errorf("install %s %s: %w", action.Kind, action.Name, toolErr)
	case len(missing) > 0:
		return nil, exit.New(exit.Failure, fmt.Sprintf("%s %s: the tool did not place it for %s; hep did not "+
			"record it there", action.Kind, action.Name, strings.Join(harnessNames(missing), ", ")))
	}

	if action.Kind == registry.KindSkill {
		return packages, nil
	}

	packages, err = r.joinDependencies(packages, func() bool { return r.stillPlans(ctx, tools, credential, action) })

	return packages, errors.Join(err, r.recordPackages(packages))
}

// stillPlans reports whether agnthub, asked again, would install the action's
// agent as things are now.
func (r *gatewayRun) stillPlans(
	ctx context.Context, tools registry.Tools, credential registry.Credential, action registryAction,
) bool {
	recorded, err := r.registryPackages()
	if err != nil {
		return false
	}

	installer, err := registry.ReadSkillInstaller(r.env.Source)
	if err != nil {
		return false
	}

	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return false
	}

	for _, run := range action.runs() {
		conflicts, _, err := r.planAgentRun(ctx, tools, credential, action, run, recorded, installer, lock)
		if err != nil || len(conflicts) > 0 {
			return false
		}
	}

	return true
}

// proveSharedCopy is packages once the skills CLI made the action's shared copy
// and before it runs again: from then on its lock no longer shows what the
// further run placed, but the copy's tree, which it returns, does.
func (r *gatewayRun) proveSharedCopy(action registryAction, packages []gateway.Package) (
	proven []gateway.Package, tree string, err error,
) {
	if tree, err = registry.TreeHash(action.copyPath); err != nil {
		return nil, "", err
	}

	proven = slices.Clone(packages)

	for i := range proven {
		if action.item(proven[i]) && proven[i].Commit == action.Commit && unprovenSkill(proven[i]) {
			proven[i].Hash = tree
		}
	}

	return proven, tree, r.recordPackages(proven)
}

// settleTrees is packages before a run that can write the skills CLI's lock:
// from then on an entry there no longer shows what an earlier stopped run
// placed. Each such receipt that has no tree takes the one its own run's lock
// entry proves now, else none ever does.
func settleTrees(packages []gateway.Package, skills map[string]registry.SkillLockEntry) []gateway.Package {
	packages = slices.Clone(packages)

	for i := range packages {
		p := &packages[i]
		if !unprovenSkill(*p) || p.Hash != "" {
			continue
		}

		placed := pendingSkillPlaced(*p, "", skills)
		p.Hash = gateway.UnprovenTree

		if tree, err := registry.TreeHash(p.Path); placed && err == nil {
			p.Hash = tree
		}
	}

	return packages
}

// verifyInstall checks each receipt of the action against what the tool
// placed: verified ones lose Pending and gain their path and hash; one with
// no trace is dropped, one with a trace stays pending so uninstall settles
// it. It returns the receipts and the harnesses not verified. An agent's
// target whose run failed counts only when its file changed from before (the
// lock's shared revision moves with another profile's run); a skill whose run
// failed, only with tree when the lock named it before (its receipts' Hash).
func (r *gatewayRun) verifyInstall(
	action registryAction,
	packages []gateway.Package,
	before *registry.AgnthubLock,
	failed []string,
	tree string,
) ([]gateway.Package, []string, error) {
	var missing, untraced []string

	verify := func(a registryAction) (map[string]gateway.Package, map[string]bool, error) {
		return r.verifyAgent(a, before, failed)
	}
	if action.Kind == registry.KindSkill {
		verify = func(a registryAction) (map[string]gateway.Package, map[string]bool, error) {
			return r.verifySkill(a, len(failed) > 0, tree)
		}
	}

	placed, traces, err := verify(action)
	if err != nil {
		return nil, nil, err
	}

	for _, harness := range action.placements() {
		i := slices.IndexFunc(packages, func(p gateway.Package) bool { return action.is(p, harness) })

		if found, ok := placed[harness]; ok {
			packages[i].Pending, packages[i].Path, packages[i].Hash = false, found.Path, found.Hash
			packages[i].Previous = nil

			continue
		}

		if harness != "" {
			missing = append(missing, harness)
		}

		if !traces[harness] {
			untraced = append(untraced, harness)
		}
	}

	// A link elsewhere to the shared copy, or to its directory, has what the
	// run put there.
	if copied, ok := placed[""]; ok {
		for i := range packages {
			p := &packages[i]

			switch {
			case !action.item(*p) || p.Pending || !r.ownPlaced(*p):
			case registry.LinksTo(p.Path, action.copyPath):
				p.Commit = action.Commit
			case registry.Aliases(p.Path, action.copyPath):
				p.Commit, p.Hash = action.Commit, copied.Hash
			}
		}
	}

	return knownTrees(slices.DeleteFunc(packages, func(p gateway.Package) bool {
		return slices.ContainsFunc(untraced, func(harness string) bool { return action.is(p, harness) })
	})), missing, nil
}

// verifyAgent finds, per harness, the file agnthub's lock records for the
// agent's key at the commit with the digest of the file there; for a target
// whose run failed (failed), only a file that is not the one before had.
func (r *gatewayRun) verifyAgent(action registryAction, before *registry.AgnthubLock, failed []string) (
	placed map[string]gateway.Package, traces map[string]bool, err error,
) {
	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	placed, traces = map[string]gateway.Package{}, map[string]bool{}
	key := registry.AgentKey(action.Source, action.Name)
	locked, previous := lock.Agent(key), before.Agent(key)

	for _, harness := range action.Harnesses {
		if locked == nil {
			continue
		}

		artifact, err := locked.Artifact(r.env.Source, harness)
		if err != nil {
			return nil, nil, err
		}

		if artifact == nil {
			continue
		}

		traces[harness] = true

		if slices.Contains(failed, harness) && previous != nil {
			old, err := previous.Artifact(r.env.Source, harness)
			if err != nil {
				return nil, nil, err
			}

			if old != nil && old.Path == artifact.Path && old.Digest == artifact.Digest {
				continue
			}
		}

		digest, err := registry.FileDigest(artifact.Path)
		if locked.Source.Revision == action.Commit && err == nil && digest == artifact.Digest {
			placed[harness] = gateway.Package{Path: artifact.Path, Hash: digest}
		}
	}

	return placed, traces, nil
}

// verifySkill finds the skill's copy, with the skills CLI's lock naming the
// Registry source and commit, and, for a harness with its own skills, its
// link to the copy or a copy of it; the other harnesses read the copy. After
// a failed run the lock entry can be an earlier run's (tree is not empty):
// then only that tree is what the tool was to place.
func (r *gatewayRun) verifySkill(action registryAction, failed bool, tree string) (
	placed map[string]gateway.Package, traces map[string]bool, err error,
) {
	complete := func(hash string) bool { return !failed || tree == "" || hash == tree }

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	copyPath, own := action.copyPath, action.own
	placed, traces = map[string]gateway.Package{}, map[string]bool{"": registry.Exists(copyPath)}

	for harness, path := range own {
		traces[harness] = registry.Exists(path)
	}

	entry, locked := skills[action.Name]
	if !locked || entry.SourceURL != action.Source || entry.Commit != action.Commit {
		return placed, traces, nil
	}

	// For one of those harnesses alone the skills CLI copies straight into its
	// directory; a shared copy there (another install's) is not this one's.
	if !action.Shared {
		harness := action.Harnesses[0]
		if info, err := os.Lstat(own[harness]); err == nil && info.IsDir() {
			if hash, err := registry.TreeHash(own[harness]); err == nil && complete(hash) {
				placed[harness] = gateway.Package{Path: own[harness], Hash: hash}
			}
		}

		return placed, traces, nil
	}

	// An unreadable copy is not verified, and stays pending.
	if hash, hashErr := registry.TreeHash(copyPath); hashErr == nil && complete(hash) {
		placed[""] = gateway.Package{Path: copyPath, Hash: hash}

		for _, harness := range action.Harnesses {
			switch {
			case own[harness] == "":
				placed[harness] = gateway.Package{Path: copyPath}
			case registry.LinksTo(own[harness], copyPath):
				placed[harness] = gateway.Package{Path: own[harness]}
			default:
				if tree, err := registry.TreeHash(own[harness]); err == nil && tree == hash {
					placed[harness] = gateway.Package{Path: own[harness], Hash: tree}
				}
			}
		}
	}

	return placed, traces, nil
}

// addDependencies records the agents and skills agnthub newly installed
// (after, not before) as dependencies.
func addDependencies(packages []gateway.Package, before, after *registry.AgnthubLock) []gateway.Package {
	add := func(p gateway.Package) {
		if registry.ValidDependency(p.Name) && !slices.Contains(packages, p) {
			packages = append(packages, p)
		}
	}

	for _, locked := range after.Agents {
		if locked.Origin != "direct" && before.Agent(locked.Key()) == nil {
			add(gateway.Package{
				Kind: gateway.PackageDependency, Name: locked.Key(), Source: locked.Source.Locator,
				Commit: locked.Source.Revision,
			})
		}
	}

	for _, skill := range after.Skills {
		if skill.Mode == "installed" && !before.HasSkill(skill.Skill, skill.Path) {
			packages = slices.DeleteFunc(packages, func(p gateway.Package) bool {
				return p.Kind == gateway.PackageDependency && p.Name == skill.Skill && p.Path == skill.Path
			})

			add(gateway.Package{
				Kind: gateway.PackageDependency, Name: skill.Skill, Source: skill.Source.Locator,
				Commit: skill.Source.Revision, Path: skill.Path, Hash: treeOf(skill.Path),
			})
		}
	}

	return packages
}

// treeOf is the tree hash of the skill at path, "" when it has none.
func treeOf(path string) string {
	hash, err := registry.TreeHash(path)
	if err != nil {
		return ""
	}

	return hash
}

// foreignEntries are what a run added to the tools' locks that did not come
// from the Registry, or (for the skill hep installed) from another source.
type foreignEntries struct {
	agents []string
	skills []string
	// others are entries hep cannot remove (the skills CLI's lock).
	others []string
}

func (f foreignEntries) describe() []string {
	var out []string

	for _, name := range append(append(slices.Clone(f.agents), f.skills...), f.others...) {
		out = append(out, registry.Printable(name))
	}

	return out
}

func (r *gatewayRun) foreignEntries(action registryAction, before, after installSnapshot) foreignEntries {
	var foreign foreignEntries

	for _, locked := range after.agents.Agents {
		if before.agents.Agent(locked.Key()) == nil && !locked.Source.FromRegistry(r.profile.RegistryGit) {
			foreign.agents = append(foreign.agents, locked.Key())
		}
	}

	for _, skill := range after.agents.Skills {
		if !before.agents.HasSkill(skill.Skill, skill.Path) && !skill.Source.FromRegistry(r.profile.RegistryGit) &&
			!slices.Contains(foreign.skills, skill.Skill) {
			foreign.skills = append(foreign.skills, skill.Skill)
		}
	}

	for name, entry := range after.skills {
		if previous, ok := before.skills[name]; ok && previous == entry {
			continue
		}

		direct := action.Kind == registry.KindSkill && name == action.Name
		if !entry.FromRegistry(r.profile.RegistryGit) || direct && entry.SourceURL != action.Source {
			foreign.others = append(foreign.others, "skill "+name+" from "+entry.SourceURL)
		}
	}

	return foreign
}

// removeForeign removes the agnthub entries a run added from elsewhere and
// drops their dependency receipts once gone.
func (r *gatewayRun) removeForeign(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	foreign foreignEntries,
	packages []gateway.Package,
) []gateway.Package {
	for _, key := range foreign.agents {
		if registry.ValidDependency(key) {
			_ = toolFailure(r.runTool(ctx, tools.Agnthub, registry.RemoveAgentArgs(key, nil), env))
		}
	}

	var names []string

	for _, name := range foreign.skills {
		if registry.ValidDependency(name) {
			names = append(names, name)
		}
	}

	if len(names) > 0 {
		_ = toolFailure(r.runTool(ctx, tools.Agnthub, registry.CleanArgs(names, nil), env))
	}

	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return packages
	}

	return slices.DeleteFunc(packages, func(p gateway.Package) bool {
		return p.Kind == gateway.PackageDependency && !dependencyLocked(lock, p.Name)
	})
}

// toolCommand runs a pinned tool, and shows what it wrote only when it fails;
// with capture its stdout is returned, never shown.
func (r *gatewayRun) toolCommand(ctx context.Context, tool string, args, env []string, capture bool) (
	[]byte, error,
) {
	home, err := r.env.Source.Home()
	if err != nil {
		return nil, err
	}

	// hep may have written the tool just now: a program started meanwhile can
	// hold the file open until it executes, and running it fails until then.
	for wait := time.Millisecond; ; wait *= 2 {
		var stdout, output bytes.Buffer

		command := exec.CommandContext(ctx, tool, args...) //nolint:gosec // G204: a pinned tool with checked arguments.
		command.Env = env
		command.Dir = home
		command.Stdout, command.Stderr = &output, &output

		if capture {
			command.Stdout = &stdout
		}

		err = command.Run()
		if !errors.Is(err, syscall.ETXTBSY) || wait > toolBusyLimit {
			if err != nil {
				r.showOutput(output.String())
			}

			return stdout.Bytes(), err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// showOutput prints what a tool that failed wrote, made safe for a terminal.
func (r *gatewayRun) showOutput(text string) {
	for line := range strings.Lines(ansi.Strip(text)) {
		if line = strings.TrimSpace(registry.Printable(line)); line != "" {
			fmt.Fprintln(r.errOut(), "  "+line)
		}
	}
}

// toolBusyLimit is the longest pause between two tries to run a tool.
const toolBusyLimit = 200 * time.Millisecond

// printSharedSkills says, before anything is installed, who else sees a skill
// picked for omp: the directory it goes into is no profile's own.
func (r *gatewayRun) printSharedSkills(actions []registryAction) {
	for _, a := range actions {
		if a.Current || a.Kind != registry.KindSkill || !slices.ContainsFunc(a.Harnesses, readsForOMP) {
			continue
		}

		fmt.Fprintf(r.errOut(), "hep: skill %s goes into ~/.agents/skills: every omp profile sees it, not only the "+
			"ones you pick, and so do other harnesses that read that directory (%s)\n", a.Name,
			strings.Join(harnessNames(r.sharedSkillReaders()), ", "))
	}
}

func readsForOMP(target string) bool { return gateway.MatchesTarget(ompHarness, target) }

// sharedSkillReaders are the harnesses besides omp that hep installs skills for
// through the shared copy.
func (r *gatewayRun) sharedSkillReaders() []string {
	return slices.DeleteFunc(registry.SupportedHarnesses(registry.KindSkill), func(id string) bool {
		return id == ompHarness || registry.HasOwnSkills(r.env.Source, id)
	})
}

// printElsewhere says which copies of the installed skills stay at another
// commit, in a skills directory this environment does not select.
func (r *gatewayRun) printElsewhere(actions []registryAction) {
	for _, a := range actions {
		for _, p := range a.elsewhere {
			// Through a linked directory it is the shared copy the run moved.
			if a.Shared && registry.Aliases(p.Path, a.copyPath) {
				continue
			}

			text := fmt.Sprintf("hep: skill %s in %s stays at %s: %s's skills are in another directory in this "+
				"environment", p.Name, r.home(p.Path), shortCommit(p.Commit), harnessName(p.Harness))

			if own, _ := gateway.LookupOwnSkills(p.Harness); own.Variable != "" {
				dir := filepath.Dir(filepath.Dir(p.Path))
				there := maps.Clone(r.env.Source)
				there[own.Variable] = dir

				// Not where the install would be refused.
				if gateway.ReadsInstalledSkills(there, p.Harness) == nil {
					text += "; to update it, install it for " + p.Harness + " with " + own.Variable + "=" +
						gateway.ShellQuote(dir)
				}
			}

			fmt.Fprintln(r.errOut(), text)
		}
	}
}
