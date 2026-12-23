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
	"strconv"
	"strings"

	"github.com/bytedance/sonic"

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
	// Current is whether every harness already has it, verified, at this
	// commit.
	Current bool
	// Shared is whether a skill has the shared copy (~/.agents/skills) its
	// harnesses read, and the ones with a skills directory of their own
	// (registry.HasOwnSkills) link to or copy. For one of those alone the
	// skills CLI copies it into that directory instead, unless hep already
	// placed a shared copy, which stays (the tool gets "universal") until the
	// skill is uninstalled.
	Shared bool
}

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
// skill's copy): with a skills directory of its own, the one for where the
// action places the skill, not for another directory's copy.
func (a registryAction) is(p gateway.Package, harness string) bool {
	kind := a.Kind
	if harness == "" {
		kind = gateway.PackageSkillCopy
	}

	if p.Kind != kind || p.Name != a.Name || p.Source != a.Source || p.Harness != harness {
		return false
	}

	own, ok := a.own[harness]

	return !ok || registry.SamePlace(p.Path, own)
}

// placements are the receipts the action leaves: one per harness, and a
// skill's shared copy.
func (a registryAction) placements() []string {
	if a.Shared {
		return append([]string{""}, a.Harnesses...)
	}

	return a.Harnesses
}

// runs are the action's tool runs: agnthub's, one per omp profile
// (registry.AgentRuns); the skills CLI's, one.
func (a registryAction) runs() [][]string {
	if a.Kind == registry.KindAgent {
		return registry.AgentRuns(a.Harnesses)
	}

	return [][]string{a.Harnesses}
}

// registryPackages are the receipts of the run's environment, a stopped
// run's settled (stoppedRuns).
func (r *gatewayRun) registryPackages() ([]gateway.Package, error) {
	install, err := r.registryInstall()
	if err != nil || install == nil {
		return nil, err
	}

	return r.stoppedRuns(install.Packages)
}

// registryActions pairs each picked entry with the selected harnesses its
// tool installs into and the ones hep already installed it into, noting the
// ones already installed at that commit.
func (r *gatewayRun) registryActions(picked []registry.Entry, selected []gateway.Detected) (
	[]registryAction, error,
) {
	recorded, err := r.registryPackages()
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

		action := registryAction{Entry: e, Source: source}
		if err := r.actionHarnesses(&action, selected, recorded); err != nil {
			return nil, err
		}

		if len(action.Harnesses) == 0 {
			continue
		}

		alone := len(action.Harnesses) == 1 && registry.HasOwnSkills(action.Harnesses[0])
		action.Shared = e.Kind == registry.KindSkill && (!alone ||
			slices.ContainsFunc(recorded, func(p gateway.Package) bool { return action.is(p, "") }))
		action.Current = true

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
) error {
	skill := action.Kind == registry.KindSkill
	ownSkills := func(harness string) bool { return skill && registry.HasOwnSkills(harness) }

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
		}

		if !slices.Contains(action.Harnesses, p.Harness) {
			action.Harnesses = append(action.Harnesses, p.Harness)
		}
	}

	return nil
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

		conflicts = append(conflicts, skillConflicts(a, skills, recorded, ours)...)
	}

	if len(conflicts) > 0 {
		return exit.New(exit.Conflict, "hep installs only where it owns what is there; nothing was changed:\n  "+
			strings.Join(conflicts, "\n  "))
	}

	return nil
}

func skillConflicts(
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
			return registry.HasOwnSkills(p.Harness) && a.item(p) && registry.Aliases(p.Path, copyPath)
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

// movedTo reports whether path holds what receipt p placed, its harness's
// directory having moved there: nothing is left where hep placed it, and path
// is a link to the copy or has a tree hep verified.
func movedTo(p gateway.Package, path, copyPath string) bool {
	previous := ""
	if p.Previous != nil {
		previous = p.Previous.Hash
	}

	return !registry.Exists(p.Path) && ownsSkillPlacement(path, copyPath, p.Hash, previous)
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

// verifiedCopyHash is the tree hash of the shared copy hep verified for skill
// name from source; empty when it has none.
func verifiedCopyHash(packages []gateway.Package, name, source string) string {
	copied := findPackage(packages, func(p gateway.Package) bool {
		return p.Kind == gateway.PackageSkillCopy && p.Name == name && p.Source == source && !p.Pending
	})
	if copied == nil {
		return ""
	}

	return copied.Hash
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

// ownsSkillPlacement reports whether path is still what hep placed for a
// harness with its own skills directory: a link to the copy, or a copy with
// the tree hash hep recorded for it or for the shared copy (copyHash; empty
// for none): a run that adds a harness taking no links has the skills CLI
// turn another's link into a copy, and can stop before hep records it.
func ownsSkillPlacement(path, copyPath, hash, copyHash string) bool {
	if registry.LinksTo(path, copyPath) {
		return true
	}

	if hash == "" && copyHash == "" {
		return false
	}

	tree, err := registry.TreeHash(path)

	return err == nil && (tree == hash || tree == copyHash)
}

func findPackage(packages []gateway.Package, match func(gateway.Package) bool) *gateway.Package {
	if i := slices.IndexFunc(packages, match); i >= 0 {
		return &packages[i]
	}

	return nil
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

// planAgents asks agnthub what each pending agent install would write and
// refuses, before anything changes, a plan agnthub refuses, one that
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

	for _, a := range actions {
		if a.Current || a.Kind != registry.KindAgent {
			continue
		}

		for _, run := range registry.AgentRuns(a.Harnesses) {
			found, err := r.planAgentRun(ctx, tools, credential, a, run, recorded, installer, lock)
			if err != nil {
				return err
			}

			conflicts = append(conflicts, found...)
		}
	}

	// Each harness's plan row repeats a dependency.
	conflicts = slices.Compact(conflicts)

	if len(conflicts) > 0 {
		return exit.New(exit.Conflict, "hep installs only where it owns what is there; nothing was changed:\n  "+
			strings.Join(conflicts, "\n  "))
	}

	return nil
}

// planAgentRun is planAgents's check of one agnthub run of a (harnesses).
func (r *gatewayRun) planAgentRun(
	ctx context.Context,
	tools registry.Tools,
	credential registry.Credential,
	a registryAction,
	harnesses []string,
	recorded []gateway.Package,
	installer gateway.SkillInstaller,
	lock *registry.AgnthubLock,
) ([]string, error) {
	env, err := r.registryEnv(ctx, credential)
	if err != nil {
		return nil, err
	}

	output, runErr := r.toolCommand(ctx, tools.Agnthub, registry.PlanArgs(a.Source, a.Commit, a.Name, harnesses),
		env, true)

	var plan agnthubPlan
	if err = sonic.Unmarshal(output, &plan); err != nil {
		return nil, fmt.Errorf("agnthub could not plan agent %s: %w", a.Name, errors.Join(runErr, err))
	}

	var conflicts []string

	for _, item := range plan.Items {
		path := registry.Printable(item.Path)

		switch {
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
		if item.Origin != "direct" && !item.Source.FromRegistry(r.profile.RegistryGit) {
			conflicts = append(conflicts, "agent "+a.Name+" requires agent "+registry.Printable(item.Agent)+
				" from "+registry.Printable(item.Source.Locator)+", not a Registry URL")
		}
	}

	for _, skill := range plan.Skills {
		if !skill.FromRegistry(installer, r.profile.RegistryGit) {
			conflicts = append(conflicts, "agent "+a.Name+" requires skill "+registry.Printable(skill.Skill)+
				" from "+registry.Printable(skill.Source)+", not a Registry URL")
		}

		if skill.Decision == "install" && registry.Exists(skill.Path) {
			conflicts = append(conflicts, registry.Printable(skill.Path)+" exists and is not agnthub's")
		}
	}

	if plan.Status == "refused" && len(conflicts) == 0 {
		conflicts = append(conflicts, "agnthub refuses to install agent "+a.Name)
	}

	return conflicts, nil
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

// runInstallActions runs the pinned tools for each pending action. Each
// receipt is recorded as pending before its tool runs, then as installed
// only once hep verified what the tool placed; the agents and skills
// agnthub newly installed are recorded as dependencies, also after a failed
// run; anything new in the tools' locks that did not come from the Registry
// fails the install and is removed.
func (r *gatewayRun) runInstallActions(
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
	record := func() error {
		return r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID, packages)
	}

	for _, action := range actions {
		if action.Current {
			continue
		}

		env, err := r.registryEnv(ctx, credential)
		if err != nil {
			return err
		}

		before, err := r.snapshot()
		if err != nil {
			return err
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

		if err = record(); err != nil {
			return err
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
				if env, credentialErr = r.registryEnv(ctx, credential); credentialErr != nil {
					env = registry.Env(r.env.Source, r.profile.RegistryGit, nil)

					for _, rest := range runs[i:] {
						failed = append(failed, rest...)
					}

					break
				}
			}

			args := registry.AddArgs(action.Kind, action.Source, action.Commit, action.Name, run, action.Shared)
			if runErr := r.runTool(ctx, action.tool(tools), args, env); runErr != nil {
				toolErr, failed = errors.Join(toolErr, runErr), append(failed, run...)
			}
		}

		var missing []string
		if packages, missing, err = r.verifyInstall(action, packages, before.agents, failed, tree); err != nil {
			return err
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
			return err
		}

		packages = addDependencies(packages, before.agents, after.agents)

		foreign := r.foreignEntries(action, before, after)
		if len(foreign.describe()) > 0 {
			packages = r.removeForeign(ctx, tools, env, foreign, packages)
		}

		if err = record(); err != nil {
			return err
		}

		switch {
		case len(foreign.describe()) > 0:
			return exit.New(exit.Blocked, fmt.Sprintf("%s %s: the tools installed what did not come from the "+
				"Registry; hep removed it where it could:\n  %s", action.Kind, action.Name,
				strings.Join(foreign.describe(), "\n  ")))
		case credentialErr != nil:
			return errors.Join(credentialErr, toolErr)
		case toolErr != nil:
			return fmt.Errorf("install %s %s: %w", action.Kind, action.Name, toolErr)
		case len(missing) > 0:
			return exit.New(exit.Failure, fmt.Sprintf("%s %s: the tool did not place it for %s; hep did not "+
				"record it there", action.Kind, action.Name, strings.Join(harnessNames(missing), ", ")))
		}
	}

	return nil
}

// knownTrees gives each pending skill receipt without a proven tree the one
// hep verified for the skill at its commit, in any directory: what its run
// was to place.
func knownTrees(packages []gateway.Package) []gateway.Package {
	cloned := false

	for i, p := range packages {
		if !unprovenSkill(p) {
			continue
		}

		verified := findPackage(packages, func(other gateway.Package) bool {
			return skillReceipt(other, p.Name, p.Source) && other.Commit == p.Commit && !other.Pending &&
				other.Hash != ""
		})
		if verified == nil {
			continue
		}

		if !cloned {
			packages, cloned = slices.Clone(packages), true
		}

		packages[i].Hash = verified.Hash
	}

	return packages
}

func unprovenSkill(p gateway.Package) bool {
	return p.Pending && skillReceipt(p, p.Name, p.Source) && (p.Hash == "" || p.Hash == gateway.UnprovenTree)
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
			case !action.item(*p) || p.Pending || !registry.HasOwnSkills(p.Harness):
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
			case !registry.HasOwnSkills(harness):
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
			add(gateway.Package{
				Kind: gateway.PackageDependency, Name: skill.Skill, Source: skill.Source.Locator,
				Commit: skill.Source.Revision, Path: skill.Path,
			})
		}
	}

	return packages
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

// toolFailure is why a tool run failed, "" when it did not: a removal the
// tool refuses is reported and its receipt kept, not a reason to stop.
func toolFailure(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// runTool runs a pinned tool in the home directory (user scope) with env,
// its output on stderr: stdout stays for hep's own result.
func (r *gatewayRun) runTool(ctx context.Context, tool string, args, env []string) error {
	_, err := r.toolCommand(ctx, tool, args, env, false)

	return err
}

// toolCommand runs a pinned tool; with capture its stdout is returned
// instead of shown.
func (r *gatewayRun) toolCommand(ctx context.Context, tool string, args, env []string, capture bool) (
	[]byte, error,
) {
	home, err := r.env.Source.Home()
	if err != nil {
		return nil, err
	}

	var stdout bytes.Buffer

	command := exec.CommandContext(ctx, tool, args...) //nolint:gosec // G204: a pinned tool with checked arguments.
	command.Env = env
	command.Dir = home
	command.Stdout, command.Stderr = r.errOut(), r.errOut()

	if capture {
		command.Stdout = &stdout
	}

	err = command.Run()

	return stdout.Bytes(), err
}

// printActions lists what the tools will do.
func (r *gatewayRun) printActions(actions []registryAction) {
	for _, a := range actions {
		if !a.Current {
			fmt.Fprintf(r.errOut(), "  %-12s install %s %s (%s)\n", strings.Join(harnessNames(a.Harnesses), ", "),
				a.Kind, a.Label(), shortCommit(a.Commit))
		}
	}
}

// printSharedSkills says, before anything is installed, who else sees a skill
// picked for omp: the directory it goes into is no profile's own.
func (r *gatewayRun) printSharedSkills(actions []registryAction) {
	for _, a := range actions {
		if a.Current || a.Kind != registry.KindSkill || !slices.ContainsFunc(a.Harnesses, readsForOMP) {
			continue
		}

		fmt.Fprintf(r.errOut(), "hep: skill %s goes into ~/.agents/skills: every omp profile sees it, not only the "+
			"ones you pick, and so do other harnesses that read that directory (%s)\n", a.Name,
			strings.Join(harnessNames(sharedSkillReaders()), ", "))
	}
}

func readsForOMP(target string) bool { return gateway.MatchesTarget(ompHarness, target) }

// sharedSkillReaders are the harnesses besides omp that hep installs skills for
// through the shared copy.
func sharedSkillReaders() []string {
	return slices.DeleteFunc(registry.SupportedHarnesses(registry.KindSkill), func(id string) bool {
		return id == ompHarness || registry.HasOwnSkills(id)
	})
}

// harnessNames are the labels of install targets.
func harnessNames(targets []string) []string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, targetLabel(target))
	}

	return names
}

// targetLabel is an install target's label ("omp (profile work)").
func targetLabel(target string) string {
	id, profile := gateway.ParseTarget(target)

	return gateway.Label(harnessName(id), profile)
}

func shortCommit(commit string) string { return commit[:min(len(commit), 7)] }

type registryEntryReport struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Source string `json:"source"`
	Commit string `json:"commit"`
	// Commands are the tool runs that install it: agnthub's, one per omp
	// profile.
	Commands  [][]string `json:"commands,omitempty"`
	Harnesses []string   `json:"harnesses"`
	Changed   bool       `json:"changed"`
}

type registryInstallReport struct {
	Env     string                `json:"env"`
	Product string                `json:"product"`
	Entries []registryEntryReport `json:"entries"`
	Config  harnessReport         `json:"config"`
	DryRun  bool                  `json:"dry_run"`
}

func (r *gatewayRun) printRegistryInstall(
	plan *gateway.InstallPlan,
	actions []registryAction,
	tools registry.Tools,
	dryRun bool,
) error {
	report := registryInstallReport{
		Env: r.profile.Name, Product: gateway.ProductRegistry, DryRun: dryRun, Entries: []registryEntryReport{},
	}

	for _, harness := range plan.Plans {
		report.Config = harnessReport{
			ID: harness.ID, Name: harness.Name, Files: harness.Files, Changed: len(harness.Changes) > 0,
			Kept: harness.Kept,
		}
	}

	for _, a := range actions {
		entry := registryEntryReport{
			Kind: a.Kind, Name: a.Name, Source: a.Source, Commit: a.Commit, Harnesses: a.Harnesses, Changed: !a.Current,
		}

		for _, run := range a.runs() {
			entry.Commands = append(entry.Commands, append([]string{a.tool(tools)},
				registry.AddArgs(a.Kind, a.Source, a.Commit, a.Name, run, a.Shared)...))
		}

		report.Entries = append(report.Entries, entry)
	}

	r.printElsewhere(actions)

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

	if dryRun {
		for _, harness := range plan.Plans {
			for _, change := range harness.Changes {
				fmt.Fprint(w, gateway.Diff(change))
			}
		}

		for _, entry := range report.Entries {
			for _, command := range entry.Commands {
				if entry.Changed {
					fmt.Fprintln(w, "would run: "+strings.Join(command, " "))
				}
			}
		}

		if !plan.Changed() && !slices.ContainsFunc(report.Entries, func(e registryEntryReport) bool {
			return e.Changed
		}) {
			fmt.Fprintln(w, "Nothing to change.")
		}

		return nil
	}

	fmt.Fprintf(w, "%s:\n", r.env.styleOf(w).Named(registryName))

	for _, a := range actions {
		status := "up to date"
		if !a.Current {
			status = "installed"
		}

		fmt.Fprintf(w, "  %s %s (%s): %s in %s\n", a.Kind, a.Label(), shortCommit(a.Commit), status,
			strings.Join(harnessNames(a.Harnesses), ", "))
	}

	for _, file := range report.Config.Files {
		fmt.Fprintf(w, "  agnthub's skill installer is the pinned skills CLI (%s)\n", r.home(file))
	}

	fmt.Fprintln(w, "Start a new session in each harness to use them.")

	return nil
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

// ---------------------------------------------------------------- uninstall

// registryRemoval is one entry removed from some harnesses.
type registryRemoval struct {
	gateway.Package
	// Receipts are the entry's in those harnesses: one each, and for a skill
	// one per own skills directory of a harness hep installed it into.
	Receipts []gateway.Package
}

// item reports whether p is a receipt of the removal's entry (any harness).
func (removal registryRemoval) item(p gateway.Package) bool {
	return p.Kind == removal.Kind && p.Name == removal.Name && p.Source == removal.Source
}

// receiptHarnesses are the install targets of packages, once each.
func receiptHarnesses(packages []gateway.Package) []string {
	targets := make([]string, 0, len(packages))

	for _, p := range packages {
		if !slices.Contains(targets, p.Harness) {
			targets = append(targets, p.Harness)
		}
	}

	return targets
}

// registryRemovals groups the agents and skills on the named harnesses
// (every one when names is empty) by entry; skill copies and dependencies
// are settled after them.
func registryRemovals(packages []gateway.Package, names []string) []registryRemoval {
	var removals []registryRemoval

	for _, p := range packages {
		if p.Kind != registry.KindAgent && p.Kind != registry.KindSkill ||
			len(names) > 0 && !slices.ContainsFunc(names, func(name string) bool {
				return p.Harness != "" && gateway.MatchesTarget(name, p.Harness)
			}) {
			continue
		}

		i := slices.IndexFunc(removals, func(removal registryRemoval) bool { return removal.item(p) })
		if i < 0 {
			removals = append(removals, registryRemoval{Package: p})
			i = len(removals) - 1
		}

		removals[i].Receipts = append(removals[i].Receipts, p)
	}

	return removals
}

// dependencyNames are the outstanding dependencies' names for agnthub,
// once each.
func dependencyNames(packages []gateway.Package) []string {
	var names []string

	for _, p := range packages {
		if p.Kind == gateway.PackageDependency && registry.ValidDependency(p.Name) && !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}

	return names
}

// registryUninstall is what one uninstall did.
type registryUninstall struct {
	// keyDeleted and logout are what --logout did.
	keyDeleted *bool
	logout     *logoutReport
	removed    []registryEntryReport
	// kept are what stays installed and recorded, and why.
	kept []string
	// notFound are skills no longer where hep recorded them, nor in the
	// directory this environment selects; hep no longer records them.
	notFound []string
	// shared are skills removed from a harness that can still read the shared
	// copy, which other harnesses use.
	shared []string
	// leftDependencies are dependencies agnthub kept (reused, still
	// required or changed) that hep no longer tracks.
	leftDependencies []string
	restored         bool
	// keyKept: --logout kept the key, which a key-mode install still
	// recorded (what the tools did not remove) uses.
	keyKept bool
}

func (r *gatewayRun) uninstallRegistry(ctx context.Context, names []string, dryRun, yes, force, logout bool) error {
	install, err := r.registryInstall()
	if err != nil {
		return err
	}

	if install == nil {
		if len(names) > 0 {
			return exit.New(exit.NotFound, registryName+" is not installed for --env "+r.profile.Name)
		}

		result := &registryUninstall{}
		if logout && !dryRun {
			err = r.registryLogout(ctx, result, nil)
		}

		return errors.Join(err, r.printRegistryUninstall(result, true, dryRun))
	}

	if install.Packages, err = r.stoppedRuns(install.Packages); err != nil {
		return err
	}

	for _, name := range names {
		if !slices.ContainsFunc(install.Packages, func(p gateway.Package) bool {
			return p.Harness != "" && gateway.MatchesTarget(name, p.Harness)
		}) {
			return exit.New(exit.NotFound, targetLabel(name)+" has nothing from "+registryName+" for --env "+
				r.profile.Name)
		}
	}

	// The key is the Registry's, shared by every harness it installed into.
	if logout && len(names) > 0 && install.Auth == gateway.AuthKey {
		var remaining []string

		for _, p := range install.Packages {
			if p.Harness != "" && !slices.ContainsFunc(names, func(name string) bool {
				return gateway.MatchesTarget(name, p.Harness)
			}) && !slices.Contains(remaining, p.Harness) {
				remaining = append(remaining, p.Harness)
			}
		}

		if len(remaining) > 0 {
			return exit.New(exit.Usage, "--logout deletes the key "+strings.Join(harnessNames(remaining), ", ")+
				" still use; uninstall them too, or leave out --logout")
		}
	}

	removals := registryRemovals(install.Packages, names)
	agnthub := len(dependencyNames(install.Packages)) > 0 ||
		slices.ContainsFunc(removals, func(removal registryRemoval) bool { return removal.Kind == registry.KindAgent })

	box, err := r.toolbox()
	if err != nil {
		return err
	}

	if dryRun {
		return r.printRegistryDryUninstall(install, removals, box.Paths(), len(names) == 0, force)
	}

	if len(removals) > 0 && r.interactive() && !yes {
		for _, removal := range removals {
			fmt.Fprintf(r.errOut(), "  %-12s remove  %s %s\n",
				strings.Join(harnessNames(receiptHarnesses(removal.Receipts)), ", "), removal.Kind, removal.Name)
		}

		ok, err := r.confirm(ctx, "Remove these?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	var (
		tools registry.Tools
		env   []string
	)

	if agnthub {
		if tools, err = box.Ensure(ctx, true, false); err != nil {
			return err
		}

		// No key: removing reads nothing from the Registry.
		env = registry.Env(r.env.Source, r.profile.RegistryGit, nil)
	}

	result := &registryUninstall{}
	left := slices.Clone(install.Packages)
	record := func() error {
		return r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID, left)
	}

	for _, removal := range removals {
		var (
			gone, notFound []gateway.Package
			kept           []string
		)

		if removal.Kind == registry.KindAgent {
			gone, kept, err = r.removeAgent(ctx, tools, env, removal)
		} else {
			gone, notFound, kept = r.removeSkill(removal, left)
		}

		if err != nil {
			return err
		}

		left = slices.DeleteFunc(left, func(p gateway.Package) bool {
			return slices.Contains(gone, p) || slices.Contains(notFound, p)
		})

		result.kept = append(result.kept, kept...)

		for _, p := range notFound {
			result.notFound = append(result.notFound, "skill "+p.Name+" in "+harnessName(p.Harness)+": not found at "+
				r.home(p.Path))
		}

		if len(gone) > 0 {
			result.removed = append(result.removed, registryEntryReport{
				Kind: removal.Kind, Name: removal.Name, Source: removal.Source, Commit: removal.Commit,
				Harnesses: receiptHarnesses(gone), Changed: true,
			})
		}

		if err = record(); err != nil {
			return err
		}
	}

	left = r.settleSkillCopies(left, result)
	result.noteShared(left)

	if len(dependencyNames(left)) > 0 {
		if left, err = r.cleanDependencies(
			ctx,
			tools,
			env,
			left,
			dependencyRuns(install.Packages),
			result,
		); err != nil {
			return err
		}
	}

	if err = record(); err != nil {
		return err
	}

	if len(left) == 0 {
		plan, err := r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force)
		if err != nil {
			return err
		}

		if err = r.service.ApplyUninstall(plan); err != nil {
			return err
		}

		r.printKept(plan.Plans)

		result.restored = true
	}

	var logoutErr error

	if logout {
		var removed []*gateway.Install
		if result.restored {
			removed = append(removed, install)
		}

		// What the tools did not remove (changed since, or a lock hep could
		// not rewrite) keeps a key-mode install recorded: its key stays.
		result.keyKept = install.Auth == gateway.AuthKey && len(left) > 0
		logoutErr = r.registryLogout(ctx, result, removed)
	}

	if err = r.printRegistryUninstall(result, false, false); err != nil {
		return errors.Join(logoutErr, err)
	}

	if len(result.kept) > 0 {
		return errors.Join(logoutErr, exit.New(exit.Blocked, "hep left these installed and still records them:\n  "+
			strings.Join(result.kept, "\n  ")))
	}

	return logoutErr
}

// noteShared notes the removed skills whose shared copy other harnesses of left
// still use.
func (result *registryUninstall) noteShared(left []gateway.Package) {
	for _, entry := range result.removed {
		readers := slices.DeleteFunc(slices.Clone(entry.Harnesses), registry.HasOwnSkills)
		if entry.Kind != registry.KindSkill || len(readers) == 0 ||
			!slices.ContainsFunc(left, func(p gateway.Package) bool {
				return p.Kind == gateway.PackageSkillCopy && p.Name == entry.Name && p.Source == entry.Source
			}) {
			continue
		}

		var users []string

		for _, p := range left {
			if skillReceipt(p, entry.Name, entry.Source) && p.Harness != "" && !slices.Contains(users, p.Harness) {
				users = append(users, p.Harness)
			}
		}

		if len(users) > 0 {
			result.shared = append(result.shared, fmt.Sprintf("skill %s stays in ~/.agents/skills for %s, so %s can "+
				"still see it", entry.Name, strings.Join(harnessNames(users), ", "),
				strings.Join(harnessNames(readers), ", ")))
		}
	}
}

// registryLogout is uninstall --logout of the Registry once removed went
// (its record, when nothing is left), recorded in result; the key stays
// while result.keyKept.
func (r *gatewayRun) registryLogout(ctx context.Context, result *registryUninstall, removed []*gateway.Install) error {
	deleted, report, err := r.logoutProduct(ctx, removed, result.keyKept)
	result.keyDeleted, result.logout = &deleted, report

	return err
}

// stoppedRuns has each pending receipt over one hep verified at an earlier
// commit stand for that one while the tool's lock still has its commit: the
// run stopped before its tool changed anything; the others get the tree hep
// has verified since (knownTrees).
func (r *gatewayRun) stoppedRuns(packages []gateway.Package) ([]gateway.Package, error) {
	if !slices.ContainsFunc(packages, func(p gateway.Package) bool { return p.Previous != nil }) {
		return knownTrees(packages), nil
	}

	agents, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return nil, err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return nil, err
	}

	packages = slices.Clone(packages)

	for i, p := range packages {
		if p.Previous == nil {
			continue
		}

		var commit string

		if p.Kind == registry.KindAgent {
			if locked := agents.Agent(registry.AgentKey(p.Source, p.Name)); locked != nil {
				commit = locked.Source.Revision
			}
		} else if entry, ok := skills[p.Name]; ok && entry.SourceURL == p.Source {
			commit = entry.Commit
		}

		if commit == p.Previous.Commit {
			packages[i] = *p.Previous
		}
	}

	return knownTrees(packages), nil
}

// removeAgent removes an agent from its harnesses by agnthub's key while
// agnthub's lock still records it at the commit hep installed and each file
// is still what hep verified; it returns the receipts of what is gone
// (verified) and why the other harnesses keep it.
func (r *gatewayRun) removeAgent(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	removal registryRemoval,
) (gone []gateway.Package, kept []string, err error) {
	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	records, err := registry.ReadAgnthubRecords(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	key := registry.AgentKey(removal.Source, removal.Name)
	locked := lock.Agent(key)
	label := "agent " + removal.Name + " in "

	// A receipt hep verified is checked by its file (path and digest): the
	// lock's revision is shared by every profile, and a failed upgrade of one
	// leaves another's receipt at the earlier commit.

	paths := map[string]string{}

	var present []gateway.Package

	for _, receipt := range removal.Receipts {
		harness := receipt.Harness
		paths[harness] = receipt.Path

		var artifact *registry.LockedArtifact
		if locked != nil {
			if artifact, err = r.receiptArtifact(locked, harness, receipt.Path); err != nil {
				return nil, nil, err
			}
		}

		switch {
		case artifact == nil && (receipt.Path == "" || !registry.Exists(receipt.Path)):
			gone = append(gone, receipt)
		case artifact == nil:
			kept = append(kept, label+targetLabel(harness)+": agnthub no longer records "+receipt.Path)
		case receipt.Hash == "" && locked.Source.Revision != removal.Commit:
			kept = append(kept, label+targetLabel(harness)+": agnthub's lock has it at another commit than hep "+
				"installed ("+registry.Printable(shortCommit(locked.Source.Revision))+")")
		default:
			paths[harness] = artifact.Path

			if digest, err := registry.FileDigest(artifact.Path); receipt.Hash != "" && (err != nil ||
				digest != receipt.Hash) {
				kept = append(kept, label+targetLabel(harness)+": "+artifact.Path+" changed since hep installed it")

				continue
			}

			// agnthub removes every file of the agent its binding selects;
			// hep removes only what it recorded, so that must be the one.
			if selected := bindingArtifacts(locked, records, harness); len(selected) != 1 ||
				selected[0] != artifact.Path {
				kept = append(kept, label+targetLabel(harness)+": agnthub's binding there selects "+
					strconv.Itoa(len(selected))+" files of the agent, not "+artifact.Path+" alone")

				continue
			}

			present = append(present, receipt)
		}
	}

	if len(present) == 0 {
		return gone, kept, nil
	}

	var failed []string

	for _, run := range registry.AgentRuns(receiptHarnesses(present)) {
		args := registry.RemoveAgentArgs(key, run)
		if failure := toolFailure(r.runTool(ctx, tools.Agnthub, args, env)); failure != "" {
			failed = append(failed, run...)
			kept = append(kept, label+strings.Join(harnessNames(run), ", ")+": agnthub remove failed: "+failure)
		}
	}

	if lock, err = registry.ReadAgnthubLock(r.env.Source); err != nil {
		return nil, nil, err
	}

	locked = lock.Agent(key)

	for _, receipt := range present {
		harness := receipt.Harness
		if slices.Contains(failed, harness) {
			continue
		}

		var artifact *registry.LockedArtifact
		if locked != nil {
			if artifact, err = r.receiptArtifact(locked, harness, paths[harness]); err != nil {
				return nil, nil, err
			}
		}

		if artifact == nil && !registry.Exists(paths[harness]) {
			gone = append(gone, receipt)
		} else {
			kept = append(kept, label+targetLabel(harness)+": agnthub kept "+paths[harness])
		}
	}

	return gone, kept, nil
}

// receiptArtifact is locked's file for target at path, where hep recorded
// it (whatever the environment's omp root is now); for a receipt without a
// path, the one in the target's directory.
func (r *gatewayRun) receiptArtifact(locked *registry.LockedAgent, target, path string) (
	*registry.LockedArtifact, error,
) {
	if path == "" {
		return locked.Artifact(r.env.Source, target)
	}

	harness := registry.AgnthubHarness(target)

	for i := range locked.Artifacts {
		if locked.Artifacts[i].Harness == harness && locked.Artifacts[i].Path == path {
			return &locked.Artifacts[i], nil
		}
	}

	return nil, nil
}

// removeSkill removes what hep placed for a skill in the harnesses, in every
// directory it recorded, whichever this environment selects: an own skill's
// link to the copy (or copy with the tree hash hep recorded, or what a run
// that stopped before hep verified it shows it placed: pendingSkillPlaced);
// the other harnesses read the copy, which settleSkillCopies removes once no
// harness of hep's uses it. Nothing hep cannot prove it placed is removed.
// notFound are the own skills that are at no place hep knows (movedSkill).
func (r *gatewayRun) removeSkill(removal registryRemoval, left []gateway.Package) (
	gone, notFound []gateway.Package, kept []string,
) {
	label := "skill " + removal.Name + " in "
	everywhere := label + strings.Join(harnessNames(receiptHarnesses(removal.Receipts)), ", ")

	copyPath, err := registry.SkillCopy(r.env.Source, removal.Name)
	if err != nil {
		return nil, nil, []string{everywhere + ": " + err.Error()}
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return nil, nil, []string{everywhere + ": " + err.Error()}
	}

	// The lock is hep's while it has the skill at a commit hep recorded for
	// it: an upgrade that failed in one harness leaves two.
	entry, locked := skills[removal.Name]
	if locked && (entry.SourceURL != removal.Source || !slices.ContainsFunc(left, func(p gateway.Package) bool {
		return skillReceipt(p, removal.Name, removal.Source) && p.Commit == entry.Commit
	})) {
		return nil, nil, []string{everywhere + ": the skills CLI's lock has it from " +
			registry.Printable(entry.SourceURL) + " at " + registry.Printable(shortCommit(entry.Commit)) +
			", not what hep installed"}
	}

	copyReceipt := findPackage(left, func(p gateway.Package) bool {
		return p.Kind == gateway.PackageSkillCopy && p.Name == removal.Name && p.Source == removal.Source
	})
	verifiedCopy := copyReceipt != nil && !copyReceipt.Pending
	copyHash := verifiedCopyHash(left, removal.Name, removal.Source)

	for _, receipt := range removal.Receipts {
		harness := receipt.Harness

		if registry.HasOwnSkills(harness) && !registry.Exists(receipt.Path) {
			switch moved := r.movedSkill(receipt, left, copyPath); {
			case moved == "":
				notFound = append(notFound, receipt)
			case os.RemoveAll(moved) != nil || registry.Exists(moved):
				kept = append(kept, label+harnessName(harness)+": hep could not remove "+moved)
			default:
				gone = append(gone, receipt)
			}

			continue
		}

		switch {
		case !registry.HasOwnSkills(harness):
			gone = append(gone, receipt)
		case verifiedCopy && registry.Aliases(receipt.Path, copyPath):
			// It reads the shared copy hep verified through its linked
			// skills directory; the copy settles with the others'.
			gone = append(gone, receipt)
		case receipt.Pending && !previousSkillStands(receipt, copyPath) &&
			!pendingSkillPlaced(receipt, copyPath, skills):
			kept = append(kept, label+harnessName(harness)+": hep's install did not finish, and nothing shows "+
				receipt.Path+" is what it placed")
		case !receipt.Pending && !ownsSkillPlacement(receipt.Path, copyPath, receipt.Hash, copyHash):
			kept = append(kept, label+harnessName(harness)+": "+receipt.Path+" is no longer what hep installed")
		case os.RemoveAll(receipt.Path) != nil || registry.Exists(receipt.Path):
			kept = append(kept, label+harnessName(harness)+": hep could not remove "+receipt.Path)
		default:
			gone = append(gone, receipt)
		}
	}

	// Without a shared copy hep verified, whose settling removes the lock
	// entry, it goes with the last own copy at its commit (once no unverified
	// copy is left to settle), whose receipt stays until it has, so a later
	// uninstall retries it. A copy left at an earlier commit, in another
	// directory, does not hold it: hep could then no longer match the two.
	used := slices.ContainsFunc(left, func(p gateway.Package) bool {
		return registry.HasOwnSkills(p.Harness) && removal.item(p) && p.Commit == entry.Commit &&
			!slices.Contains(gone, p) && !slices.Contains(notFound, p)
	})
	ownSkills := func(p gateway.Package) bool { return registry.HasOwnSkills(p.Harness) }

	if locked && (len(notFound) > 0 || slices.ContainsFunc(gone, ownSkills)) && !used && !verifiedCopy &&
		(copyReceipt == nil || !registry.Exists(copyPath)) {
		if err = registry.RemoveSkillLockEntry(r.env.Source, removal.Name, removal.Source, entry.Commit); err != nil {
			retried := notFound
			notFound = nil

			gone = slices.DeleteFunc(gone, func(p gateway.Package) bool {
				if ownSkills(p) {
					retried = append(retried, p)
				}

				return ownSkills(p)
			})

			kept = append(kept, label+strings.Join(harnessNames(receiptHarnesses(retried)), ", ")+
				": removed, but not from the skills CLI's lock: "+err.Error())
		}
	}

	return gone, notFound, kept
}

// movedSkill is where the own skill of receipt, gone from where hep placed
// it, moved with its harness's directory: the one this environment selects,
// while no other receipt of left is for it (another directory's, or the
// shared copy's through a linked one); "" when it is not there.
func (r *gatewayRun) movedSkill(receipt gateway.Package, left []gateway.Package, copyPath string) string {
	own, err := registry.OwnSkill(r.env.Source, receipt.Harness, receipt.Name)
	if err != nil || !movedTo(receipt, own, copyPath) || slices.ContainsFunc(left, func(p gateway.Package) bool {
		return skillReceipt(p, receipt.Name, receipt.Source) &&
			(registry.SamePlace(p.Path, own) || registry.Aliases(own, p.Path))
	}) {
		return ""
	}

	return own
}

// skillReceipt reports whether p is a receipt of skill name from source:
// a harness's or its copy's.
func skillReceipt(p gateway.Package, name, source string) bool {
	return p.Name == name && p.Source == source && (p.Kind == registry.KindSkill || p.Kind == gateway.PackageSkillCopy)
}

// previousSkillStands reports whether what is at a pending skill receipt's
// path is still what the receipt hep verified there earlier placed. The lock
// does not always tell (stoppedRuns): another directory's copy can already be
// at the pending commit.
func previousSkillStands(p gateway.Package, copyPath string) bool {
	return p.Previous != nil && ownsSkillPlacement(p.Path, copyPath, p.Previous.Hash, "")
}

// pendingSkillPlaced reports whether what is at a pending skill receipt's
// path is what its run placed: a directory with the tree hep knows for the
// skill at that commit (its Hash), whatever the skills CLI's lock names since;
// or the lock names its source and commit, and it links to the copy (the only
// symlink the skills CLI places) or the entry can only be that run's own (an
// empty Hash: settleTrees).
func pendingSkillPlaced(p gateway.Package, copyPath string, skills map[string]registry.SkillLockEntry) bool {
	entry, locked := skills[p.Name]
	named := locked && entry.SourceURL == p.Source && entry.Commit == p.Commit

	// A tree hep knows is proof by itself, also once another directory's run
	// moved the lock on.
	if !named && (p.Hash == "" || p.Hash == gateway.UnprovenTree) {
		return false
	}

	info, err := os.Lstat(p.Path)

	switch {
	case err != nil:
		return false
	case info.Mode()&os.ModeSymlink != 0:
		return registry.LinksTo(p.Path, copyPath)
	case !info.IsDir():
		return false
	case p.Hash == "":
		return true
	}

	hash, err := registry.TreeHash(p.Path)

	return err == nil && hash == p.Hash
}

// settleSkillCopies removes each skill copy hep placed that no harness of
// hep's uses any more, while it is still the tree hep verified (or what a
// run that stopped before hep verified it shows it placed:
// pendingSkillPlaced), the skills CLI's lock still has it from the Registry
// at that commit, and no harness links to it; then its lock entry.
// A copy already gone is settled once its lock entry is.
func (r *gatewayRun) settleSkillCopies(left []gateway.Package, result *registryUninstall) []gateway.Package {
	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		result.kept = append(result.kept, "skill copies: "+err.Error())

		return left
	}

	return slices.DeleteFunc(left, func(p gateway.Package) bool {
		if p.Kind != gateway.PackageSkillCopy || slices.ContainsFunc(left, func(other gateway.Package) bool {
			return other.Kind == registry.KindSkill && other.Name == p.Name && other.Source == p.Source
		}) {
			return false
		}

		label := "skill " + p.Name + "'s copy " + p.Path + ": "
		entry, locked := skills[p.Name]
		named := locked && entry.SourceURL == p.Source && entry.Commit == p.Commit

		if !registry.Exists(p.Path) {
			if named {
				if err := registry.RemoveSkillLockEntry(r.env.Source, p.Name, p.Source, p.Commit); err != nil {
					result.kept = append(result.kept, label+"gone, but still in the skills CLI's lock: "+err.Error())

					return false
				}
			}

			return true
		}

		ownSkills := gateway.OwnSkillHarnesses()
		linked := slices.IndexFunc(ownSkills, func(o gateway.OwnSkills) bool {
			own, err := registry.OwnSkill(r.env.Source, o.Harness, p.Name)

			return err == nil && registry.LinksTo(own, p.Path)
		})
		hash, hashErr := registry.TreeHash(p.Path)

		switch {
		case locked && !named:
			result.kept = append(result.kept, label+"the skills CLI's lock has it from "+
				registry.Printable(entry.SourceURL)+", not what hep installed")
		case linked >= 0:
			result.kept = append(result.kept, label+harnessName(ownSkills[linked].Harness)+" links to it")
		case p.Pending && !pendingSkillPlaced(p, "", skills):
			result.kept = append(result.kept, label+"hep's install did not finish, and nothing shows it is what it "+
				"placed")
		case !p.Pending && (hashErr != nil || hash != p.Hash):
			result.kept = append(result.kept, label+"it changed since hep installed it")
		case os.RemoveAll(p.Path) != nil:
			result.kept = append(result.kept, label+"hep could not remove it")
		default:
			// Gone, but in the lock: the receipt stays so a later uninstall
			// retries the entry.
			if locked {
				if err := registry.RemoveSkillLockEntry(r.env.Source, p.Name, p.Source, p.Commit); err != nil {
					result.kept = append(result.kept, label+"removed, but not from the skills CLI's lock: "+err.Error())

					return false
				}
			}

			result.removed = append(result.removed, registryEntryReport{
				Kind: registry.KindSkill, Name: p.Name, Source: p.Source, Commit: p.Commit, Changed: true,
				Harnesses: []string{},
			})

			return true
		}

		return false
	})
}

// cleanDependencies asks agnthub to remove the outstanding dependencies
// hep's installs brought in, which it does only where it installed them,
// they are unchanged and no remaining agent requires them, once per run
// (dependencyRuns: agnthub needs each omp profile's binding); the ones gone
// are no longer recorded, nor (once no agent of hep's is left) the ones
// agnthub kept.
func (r *gatewayRun) cleanDependencies(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	left []gateway.Package,
	runs [][]string,
	result *registryUninstall,
) ([]gateway.Package, error) {
	var (
		lock    *registry.AgnthubLock
		records registry.AgnthubRecords
		err     error
	)

	for _, run := range runs {
		if lock, err = registry.ReadAgnthubLock(r.env.Source); err != nil {
			return nil, err
		}

		if records, err = registry.ReadAgnthubRecords(r.env.Source); err != nil {
			return nil, err
		}

		// Each binding's run names only what agnthub selects there: it
		// refuses a name it has outside the run's harnesses.
		present := bindingDependencies(lock, records, dependencyNames(left), run)

		if len(present) == 0 {
			continue
		}

		if failure := toolFailure(
			r.runTool(ctx, tools.Agnthub, registry.CleanArgs(present, run), env),
		); failure != "" {
			result.kept = append(result.kept, "dependencies "+registry.Printable(strings.Join(present, ", "))+
				": agnthub remove --clean-dependencies failed: "+failure)

			return left, nil
		}
	}

	if lock, err = registry.ReadAgnthubLock(r.env.Source); err != nil {
		return nil, err
	}

	agentsLeft := slices.ContainsFunc(left, func(p gateway.Package) bool { return p.Kind == registry.KindAgent })

	return slices.DeleteFunc(left, func(p gateway.Package) bool {
		if p.Kind != gateway.PackageDependency {
			return false
		}

		if !dependencyLocked(lock, p.Name) {
			return true
		}

		if !agentsLeft && !slices.Contains(result.leftDependencies, p.Name) {
			result.leftDependencies = append(result.leftDependencies, registry.Printable(p.Name))
		}

		return !agentsLeft
	}), nil
}

// dependencyLocked reports whether agnthub's lock still has the dependency
// name (an agent's key or a skill's name).
func dependencyLocked(lock *registry.AgnthubLock, name string) bool {
	return lock.Agent(name) != nil || lock.HasSkill(name, "")
}

// bindingDependencies are the names agnthub's lock still has that the
// run's `agnthub remove` selects (registry.AgnthubRecords.Selects): an
// agent's file or a skill's directory in one of its harness bindings.
func bindingDependencies(lock *registry.AgnthubLock, records registry.AgnthubRecords, names, run []string) []string {
	var present []string

	for _, name := range names {
		selected := false

		if agent := lock.Agent(name); agent != nil {
			selected = slices.ContainsFunc(agent.Artifacts, func(a registry.LockedArtifact) bool {
				return records.Selects(run, a.Harness, a.Path, "")
			})
		}

		for _, skill := range lock.Skills {
			selected = selected || skill.Skill == name && slices.ContainsFunc(skill.Harnesses, func(h string) bool {
				return records.Selects(run, h, skill.Path, skill.Skill)
			})
		}

		if selected {
			present = append(present, name)
		}
	}

	return present
}

// bindingArtifacts are the paths of locked's files that `agnthub remove`
// for target selects: every one of its harness binding, in any directory
// (another PI_CONFIG_DIR root's profile of the same name too).
func bindingArtifacts(locked *registry.LockedAgent, records registry.AgnthubRecords, target string) []string {
	var paths []string

	for _, artifact := range locked.Artifacts {
		if records.Selects([]string{target}, artifact.Harness, artifact.Path, "") {
			paths = append(paths, artifact.Path)
		}
	}

	return paths
}

type registryUninstallReport struct {
	// KeyDeleted, KeyKept and Logout are set by --logout: whether a stored
	// key was deleted, or kept for a key-mode install still recorded, and
	// what it did to hep's sign-in.
	KeyDeleted *bool                 `json:"key_deleted,omitempty"`
	Logout     *logoutReport         `json:"logout,omitempty"`
	KeyKept    bool                  `json:"key_kept,omitempty"`
	Env        string                `json:"env"`
	Product    string                `json:"product"`
	Removed    []registryEntryReport `json:"removed"`
	// Kept stays installed and recorded; NotFound is no longer where hep
	// recorded it, nor recorded now; Dependencies are what agnthub kept of
	// the dependencies (reused, still required or changed); Shared are skills
	// removed from a harness that can still read the shared copy.
	Kept         []string `json:"kept"`
	NotFound     []string `json:"not_found,omitempty"`
	Shared       []string `json:"shared,omitempty"`
	Dependencies []string `json:"dependencies_kept"`
	Restored     bool     `json:"restored"`
	DryRun       bool     `json:"dry_run"`
}

func (r *gatewayRun) printRegistryUninstall(result *registryUninstall, notInstalled, dryRun bool) error {
	report := registryUninstallReport{
		Env: r.profile.Name, Product: gateway.ProductRegistry, Removed: result.removed, Kept: result.kept,
		Dependencies: result.leftDependencies, Restored: result.restored, DryRun: dryRun,
		KeyDeleted: result.keyDeleted, Logout: result.logout, KeyKept: result.keyKept, NotFound: result.notFound,
		Shared: result.shared,
	}

	if report.Removed == nil {
		report.Removed = []registryEntryReport{}
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

	if notInstalled {
		fmt.Fprintln(w, registryName+" is not installed for --env "+r.profile.Name+".")
	}

	for _, entry := range result.removed {
		if len(entry.Harnesses) == 0 {
			fmt.Fprintf(w, "  %s %s: its copy in ~/.agents/skills removed\n", entry.Kind, entry.Name)

			continue
		}

		fmt.Fprintf(w, "  %s %s removed from %s\n", entry.Kind, entry.Name,
			strings.Join(harnessNames(entry.Harnesses), ", "))
	}

	for _, shared := range result.shared {
		fmt.Fprintf(w, "  %s\n", shared)
	}

	for _, missing := range result.notFound {
		fmt.Fprintf(w, "  %s; hep no longer records it. If you moved it, remove it yourself\n", missing)
	}

	if len(result.leftDependencies) > 0 {
		fmt.Fprintf(w, "  agnthub kept dependencies others use or you changed: %s\n",
			strings.Join(result.leftDependencies, ", "))
	}

	if result.restored {
		fmt.Fprintln(w, "  agnthub's configuration restored")
	}

	switch {
	case result.keyDeleted == nil:
	case result.keyKept:
		fmt.Fprintln(w, "Kept the stored "+registryName+" key for --env "+r.profile.Name+": what hep could not "+
			"remove still installs with it.")
	case *result.keyDeleted:
		fmt.Fprintln(w, "Deleted the stored "+registryName+" key for --env "+r.profile.Name+".")
	default:
		fmt.Fprintln(w, "No "+registryName+" key was stored for --env "+r.profile.Name+".")
	}

	if result.logout != nil {
		r.printLogout(result.logout)
	}

	return nil
}

// printRegistryDryUninstall shows the agnthub commands an uninstall runs,
// the skill placements and copies hep removes itself and, when it removes
// everything, the configuration it then restores.
func (r *gatewayRun) printRegistryDryUninstall(
	install *gateway.Install,
	removals []registryRemoval,
	tools registry.Tools,
	everything, force bool,
) error {
	var lines []string

	for _, removal := range removals {
		if removal.Kind == registry.KindAgent {
			for _, run := range registry.AgentRuns(receiptHarnesses(removal.Receipts)) {
				lines = append(lines, "would run: "+strings.Join(append([]string{tools.Agnthub},
					registry.RemoveAgentArgs(registry.AgentKey(removal.Source, removal.Name), run)...), " "))
			}

			continue
		}

		for _, receipt := range removal.Receipts {
			if !registry.HasOwnSkills(receipt.Harness) || receipt.Path == "" {
				continue
			}

			path := receipt.Path
			if !registry.Exists(path) {
				copyPath, err := registry.SkillCopy(r.env.Source, receipt.Name)
				if err != nil {
					return err
				}

				if path = r.movedSkill(receipt, install.Packages, copyPath); path == "" {
					lines = append(lines, "not found: "+receipt.Path)

					continue
				}
			}

			lines = append(lines, "would remove: "+path)
		}
	}

	for _, p := range install.Packages {
		if p.Kind == gateway.PackageSkillCopy && everything && p.Path != "" {
			lines = append(lines, "would remove: "+p.Path)
		}
	}

	if names := dependencyNames(install.Packages); len(names) > 0 {
		for _, run := range dependencyRuns(install.Packages) {
			lines = append(lines, "would run: "+strings.Join(append([]string{tools.Agnthub},
				registry.CleanArgs(names, run)...), " "))
		}
	}

	var plan *gateway.UninstallPlan

	if everything {
		var err error
		if plan, err = r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force); err != nil {
			return err
		}
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, map[string]any{
			"env": r.profile.Name, "product": gateway.ProductRegistry, "dry_run": true, "actions": lines,
			"restores_config": plan != nil && plan.Changed(),
		})
	}

	w := r.out()

	if plan != nil {
		for _, harness := range plan.Plans {
			for _, change := range harness.Changes {
				fmt.Fprint(w, gateway.Diff(change))
			}
		}
	}

	for _, line := range lines {
		fmt.Fprintln(w, line)
	}

	return nil
}

// dependencyRuns are the agnthub runs that clean up the dependencies of the
// agents in packages: one unbound run, or, with agents in several omp
// profiles (which agnthub would find ambiguous), one per profile
// (registry.AgentRuns), as agnthub binds one per run.
func dependencyRuns(packages []gateway.Package) [][]string {
	var (
		targets  []string
		profiles int
	)

	for _, p := range packages {
		if p.Kind == registry.KindAgent && p.Harness != "" && !slices.Contains(targets, p.Harness) {
			targets = append(targets, p.Harness)

			if _, profile := gateway.ParseTarget(p.Harness); profile != "" {
				profiles++
			}
		}
	}

	if profiles < 2 {
		return [][]string{nil}
	}

	return registry.AgentRuns(targets)
}
