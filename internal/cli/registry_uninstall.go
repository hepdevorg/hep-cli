package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// registryPackages are the receipts of the run's environment, a stopped
// run's settled (stoppedRuns).
func (r *gatewayRun) registryPackages() ([]gateway.Package, error) {
	install, err := r.registryInstall()
	if err != nil || install == nil {
		return nil, err
	}

	return r.stoppedRuns(install.Packages)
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
	// State is what an install found: stateNew, stateUpdate or stateCurrent.
	State string `json:"state,omitempty"`
	// Identity is who published the version, when the Registry says.
	Identity *registry.Identity `json:"identity,omitempty"`
	// Advice is what a skill does, when the Registry says.
	Advice *registry.Advice `json:"advice,omitempty"`
	// Requires are the agents and skills an agent brings along.
	Requires []requirement `json:"requires,omitempty"`
	// Error is why the run did not install it.
	Error string `json:"error,omitempty"`
}

// registryRemoval is one entry removed from some harnesses.
type registryRemoval struct {
	gateway.Package
	// Receipts are the entry's in those harnesses: one each, and for a skill
	// one per own skills directory of a harness hep installed it into.
	Receipts []gateway.Package
}

// agent reports whether the entry is an agent, not a skill.
func (removal registryRemoval) agent() bool { return removal.Kind == registry.KindAgent }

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

// groupRemovals groups the agents and skills whose receipts match by entry;
// skill copies and dependencies are settled after them.
func groupRemovals(packages []gateway.Package, match func(gateway.Package) bool) []registryRemoval {
	var removals []registryRemoval

	for _, p := range packages {
		if p.Kind != registry.KindAgent && p.Kind != registry.KindSkill || !match(p) {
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
	removed []registryEntryReport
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
}

// uninstallRegistry removes what hep installed from the Registry for the named
// targets (none: every one). Anything it had to leave is an error beside the
// result. The caller holds the gateway lock.
func (r *gatewayRun) uninstallRegistry(ctx context.Context, names []string, force bool) (
	*registryUninstall, error,
) {
	result, err := r.removeReceipts(ctx, inTargets(names), force)
	if err != nil {
		return nil, err
	}

	return result, result.left()
}

// inTargets matches the receipts of the named targets, or every one without
// names.
func inTargets(names []string) func(gateway.Package) bool {
	return func(p gateway.Package) bool {
		return len(names) == 0 || slices.ContainsFunc(names, func(name string) bool {
			return p.Harness != "" && gateway.MatchesTarget(name, p.Harness)
		})
	}
}

// removeReceipts removes the agents and skills whose receipts match, with
// agnthub and in the skills' directories, while they are still what hep
// installed, and the dependencies agnthub installed for removed agents that
// nothing else needs. It keeps the record of anything it did not remove, and
// restores agnthub's configuration once nothing is left. The caller holds the
// gateway lock.
func (r *gatewayRun) removeReceipts(ctx context.Context, match func(gateway.Package) bool, force bool) (
	*registryUninstall, error,
) {
	install, removals, err := r.registryRemovals(match)
	if err != nil {
		return nil, err
	}

	box, err := r.toolbox()
	if err != nil {
		return nil, err
	}

	var (
		tools registry.Tools
		env   []string
	)

	withDependencies := cleansDependencies(install.Packages, removals)

	if withDependencies || slices.ContainsFunc(removals, registryRemoval.agent) {
		if tools, err = box.Ensure(ctx, true, false); err != nil {
			return nil, err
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
		if left, err = r.removeEntry(ctx, tools, env, removal, left, result); err != nil {
			return nil, err
		}

		if err = record(); err != nil {
			return nil, err
		}
	}

	if left, err = r.keepForAgents(left); err != nil {
		return nil, err
	}

	left = r.settleSkillCopies(left, result)
	r.noteShared(result, left)

	if withDependencies {
		away, err := r.detachDependencies(left)
		if err == nil {
			var cleaned []gateway.Package
			if cleaned, err = r.cleanDependencies(
				ctx,
				tools,
				env,
				left,
				dependencyRuns(install.Packages),
				result,
			); err == nil {
				left = cleaned
			}
		}

		var attachErr error
		if left, attachErr = r.attachDependencies(away, left); err != nil || attachErr != nil {
			return nil, errors.Join(err, attachErr, record())
		}
	}

	if err = record(); err != nil {
		return nil, err
	}

	if len(left) > 0 {
		return result, nil
	}

	plan, err := r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force)
	if err != nil {
		return nil, err
	}

	if err = r.service.ApplyUninstall(plan); err != nil {
		return nil, err
	}

	r.printKept(plan.Plans)

	result.restored = true

	return result, nil
}

// removeEntry removes one entry from its harnesses into result and returns the
// receipts still left.
func (r *gatewayRun) removeEntry(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	removal registryRemoval,
	left []gateway.Package,
	result *registryUninstall,
) ([]gateway.Package, error) {
	var (
		gone, notFound []gateway.Package
		kept           []string
		err            error
	)

	if removal.agent() {
		gone, kept, err = r.removeAgent(ctx, tools, env, removal)
	} else {
		gone, notFound, kept = r.removeSkill(removal, left)
	}

	if err != nil {
		return nil, err
	}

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

	return slices.DeleteFunc(left, func(p gateway.Package) bool {
		return slices.Contains(gone, p) || slices.Contains(notFound, p)
	}), nil
}

// cleansDependencies reports whether removals can leave agents' dependencies
// nothing needs: an agent goes, or nothing hep installed by name is left.
func cleansDependencies(packages []gateway.Package, removals []registryRemoval) bool {
	return len(dependencyNames(packages)) > 0 &&
		(slices.ContainsFunc(removals, registryRemoval.agent) || everything(packages, removals))
}

// everything reports whether removals take every agent and skill of packages.
func everything(packages []gateway.Package, removals []registryRemoval) bool {
	return !slices.ContainsFunc(packages, func(p gateway.Package) bool {
		return (p.Kind == registry.KindAgent || p.Kind == registry.KindSkill) &&
			!slices.ContainsFunc(removals, func(removal registryRemoval) bool {
				return slices.Contains(removal.Receipts, p)
			})
	})
}

// left is the error for what stayed installed; nil when nothing did.
func (result *registryUninstall) left() error {
	if len(result.kept) == 0 {
		return nil
	}

	return exit.New(exit.Blocked, "hep left these installed and still records them:\n  "+
		strings.Join(result.kept, "\n  "))
}

// noteShared notes the removed skills whose shared copy other harnesses of left
// still use.
func (r *gatewayRun) noteShared(result *registryUninstall, left []gateway.Package) {
	for _, entry := range result.removed {
		readers := slices.DeleteFunc(slices.Clone(entry.Harnesses), func(harness string) bool {
			return registry.HasOwnSkills(r.env.Source, harness)
		})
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

// registryRemovals reads the Registry's install record and the entries of it
// whose receipts match.
func (r *gatewayRun) registryRemovals(match func(gateway.Package) bool) (*gateway.Install, []registryRemoval, error) {
	install, err := r.registryInstall()
	if err != nil {
		return nil, nil, err
	}

	// Another hep can have removed it while this one asked.
	if install == nil {
		return nil, nil, exit.New(exit.NotFound, "hep has nothing from hepos Registry installed any more; nothing was "+
			"changed")
	}

	if install.Packages, err = r.stoppedRuns(install.Packages); err != nil {
		return nil, nil, err
	}

	return install, groupRemovals(install.Packages, match), nil
}

// ownPlaced reports whether hep placed the skill of receipt p in a directory of
// its harness's own, not in the shared one.
func (r *gatewayRun) ownPlaced(p gateway.Package) bool {
	if _, ok := gateway.LookupOwnSkills(p.Harness); !ok {
		return false
	}

	copyPath, err := registry.SkillCopy(r.env.Source, p.Name)

	return err != nil || p.Path != copyPath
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

	proof, err := r.skillProof(removal.Name, removal.Source, left)
	if err != nil {
		return nil, nil, []string{everywhere + ": " + err.Error()}
	}

	if proof.foreign != "" {
		return nil, nil, []string{everywhere + ": " + proof.foreign}
	}

	copyPath := proof.copyPath

	for _, receipt := range removal.Receipts {
		harness := receipt.Harness

		if r.ownPlaced(receipt) && !registry.Exists(receipt.Path) {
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

		if !r.ownPlaced(receipt) || proof.throughCopy(receipt) {
			gone = append(gone, receipt)

			continue
		}

		switch why := proof.stays(receipt); {
		case why != "":
			kept = append(kept, label+harnessName(harness)+": "+why)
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
		return r.ownPlaced(p) && removal.item(p) && p.Commit == proof.entry.Commit &&
			!slices.Contains(gone, p) && !slices.Contains(notFound, p)
	})

	if proof.locked && (len(notFound) > 0 || slices.ContainsFunc(gone, r.ownPlaced)) && !used && !proof.verified &&
		(proof.copy == nil || !registry.Exists(copyPath)) {
		if err = registry.RemoveSkillLockEntry(
			r.env.Source, removal.Name, removal.Source, proof.entry.Commit,
		); err != nil {
			retried := notFound
			notFound = nil

			gone = slices.DeleteFunc(gone, func(p gateway.Package) bool {
				if r.ownPlaced(p) {
					retried = append(retried, p)
				}

				return r.ownPlaced(p)
			})

			kept = append(kept, label+strings.Join(harnessNames(receiptHarnesses(retried)), ", ")+
				": removed, but not from the skills CLI's lock: "+err.Error())
		}
	}

	return gone, notFound, kept
}

// skillProof is what shows which of a skill's files hep placed.
type skillProof struct {
	skills map[string]registry.SkillLockEntry
	// copy is the shared copy's receipt, and verified whether hep finished it.
	copy     *gateway.Package
	copyPath string
	copyHash string
	// foreign says why the skills CLI's lock is not hep's.
	foreign  string
	entry    registry.SkillLockEntry
	locked   bool
	verified bool
}

func (r *gatewayRun) skillProof(name, source string, packages []gateway.Package) (proof skillProof, err error) {
	if proof.copyPath, err = registry.SkillCopy(r.env.Source, name); err != nil {
		return proof, err
	}

	if proof.skills, err = registry.ReadSkillLock(r.env.Source); err != nil {
		return proof, err
	}

	// The lock is hep's while it has the skill at a commit hep recorded for
	// it: an upgrade that failed in one harness leaves two.
	proof.entry, proof.locked = proof.skills[name]
	if proof.locked && (proof.entry.SourceURL != source || !slices.ContainsFunc(packages, func(p gateway.Package) bool {
		return skillReceipt(p, name, source) && p.Commit == proof.entry.Commit
	})) {
		proof.foreign = "the skills CLI's lock has it from " + registry.Printable(proof.entry.SourceURL) + " at " +
			registry.Printable(shortCommit(proof.entry.Commit)) + ", not what hep installed"
	}

	proof.copy = findPackage(packages, func(p gateway.Package) bool {
		return p.Kind == gateway.PackageSkillCopy && p.Name == name && p.Source == source
	})
	proof.verified = proof.copy != nil && !proof.copy.Pending
	proof.copyHash = verifiedCopyHash(packages, name, source)

	return proof, nil
}

// throughCopy reports whether receipt's harness reads the shared copy hep
// verified through its linked skills directory: it settles with the others'.
func (proof skillProof) throughCopy(receipt gateway.Package) bool {
	return proof.verified && registry.Aliases(receipt.Path, proof.copyPath)
}

// stays is why hep leaves the skill in receipt's own directory; "" when what is
// there is what hep placed.
func (proof skillProof) stays(receipt gateway.Package) string {
	switch {
	case receipt.Pending && !previousSkillStands(receipt, proof.copyPath) &&
		!pendingSkillPlaced(receipt, proof.copyPath, proof.skills):
		return "hep's install did not finish, and nothing shows " + receipt.Path + " is what it placed"
	case !receipt.Pending && !ownsSkillPlacement(receipt.Path, proof.copyPath, receipt.Hash, proof.copyHash):
		return receipt.Path + " is no longer what hep installed"
	default:
		return ""
	}
}

// copyStays is why hep leaves the shared copy of receipt p; "" when it is what
// hep placed.
func copyStays(p gateway.Package, skills map[string]registry.SkillLockEntry) string {
	entry, locked := skills[p.Name]
	if locked && (entry.SourceURL != p.Source || entry.Commit != p.Commit) {
		return "the skills CLI's lock has it from " + registry.Printable(entry.SourceURL) + ", not what hep installed"
	}

	if p.Pending {
		if pendingSkillPlaced(p, "", skills) {
			return ""
		}

		return "hep's install did not finish, and nothing shows it is what it placed"
	}

	if hash, err := registry.TreeHash(p.Path); err != nil || hash != p.Hash {
		return "it changed since hep installed it"
	}

	return ""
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

	used := func(p gateway.Package) bool {
		proof, err := r.skillProof(p.Name, p.Source, left)

		return err != nil || slices.ContainsFunc(left, func(other gateway.Package) bool {
			return other.Kind == registry.KindSkill && other.Name == p.Name && other.Source == p.Source &&
				// One the person changed in a tool's own directory needs no copy.
				(!r.ownPlaced(other) || proof.throughCopy(other) || proof.stays(other) == "")
		})
	}
	kept := make([]gateway.Package, 0, len(left))

	for _, p := range left {
		if p.Kind != gateway.PackageSkillCopy || used(p) || !r.settleSkillCopy(p, skills, result) {
			kept = append(kept, p)
		}
	}

	return kept
}

// settleSkillCopy is settleSkillCopies for the copy of receipt p, which no
// harness uses; it reports whether it is gone.
func (r *gatewayRun) settleSkillCopy(
	p gateway.Package, skills map[string]registry.SkillLockEntry, result *registryUninstall,
) bool {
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

	switch why := copyStays(p, skills); {
	case why != "":
		result.kept = append(result.kept, label+why)
	case linked >= 0:
		result.kept = append(result.kept, label+harnessName(ownSkills[linked].Harness)+" links to it")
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

// registryUninstallReport is what an uninstall did, or would do, to the
// Registry's agents and skills.
type registryUninstallReport struct {
	Removed []registryEntryReport `json:"removed,omitempty"`
	// Actions are what a dry run would run and remove.
	Actions []string `json:"actions,omitempty"`
	// Kept stays installed and recorded; NotFound is no longer where hep
	// recorded it, nor recorded now; Dependencies are what agnthub kept of
	// the dependencies (reused, still required or changed); Shared are skills
	// removed from a harness that can still read the shared copy.
	Kept         []string `json:"kept,omitempty"`
	NotFound     []string `json:"not_found,omitempty"`
	Shared       []string `json:"shared,omitempty"`
	Dependencies []string `json:"dependencies_kept,omitempty"`
	// Restored is whether agnthub's configuration is as before hep.
	Restored bool `json:"restored"`
}

func (result *registryUninstall) report() *registryUninstallReport {
	return &registryUninstallReport{
		Removed: result.removed, Kept: result.kept, NotFound: result.notFound, Shared: result.shared,
		Dependencies: result.leftDependencies, Restored: result.restored,
	}
}

func (r *gatewayRun) printRegistryUninstall(result *registryUninstall) {
	w := r.out()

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
}

// registryDryRun is what uninstallRegistry would do for names: the
// configuration it restores, the agnthub commands it runs, and the skill
// placements and copies hep removes itself.
func (r *gatewayRun) registryDryRun(names []string, force bool) (
	config []*gateway.Change, lines []string, err error,
) {
	return r.dryRemoval(inTargets(names), force)
}

// dryRemoval is what removeReceipts would do for match.
func (r *gatewayRun) dryRemoval(match func(gateway.Package) bool, force bool) (
	config []*gateway.Change, lines []string, err error,
) {
	recorded, err := r.registryInstall()
	if err != nil || recorded == nil {
		return nil, nil, err
	}

	install, removals, err := r.registryRemovals(match)
	if err != nil {
		return nil, nil, err
	}

	box, err := r.toolbox()
	if err != nil {
		return nil, nil, err
	}

	tools := box.Paths()

	for _, removal := range removals {
		if removal.Kind == registry.KindAgent {
			for _, run := range registry.AgentRuns(receiptHarnesses(removal.Receipts)) {
				lines = append(lines, "would run: "+strings.Join(append([]string{tools.Agnthub},
					registry.RemoveAgentArgs(registry.AgentKey(removal.Source, removal.Name), run)...), " "))
			}

			continue
		}

		for _, receipt := range removal.Receipts {
			if !r.ownPlaced(receipt) || receipt.Path == "" {
				continue
			}

			path := receipt.Path
			if !registry.Exists(path) {
				copyPath, err := registry.SkillCopy(r.env.Source, receipt.Name)
				if err != nil {
					return nil, nil, err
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
		if p.Kind == gateway.PackageSkillCopy && p.Path != "" &&
			!slices.ContainsFunc(install.Packages, func(other gateway.Package) bool {
				return other.Kind == registry.KindSkill && other.Name == p.Name && other.Source == p.Source &&
					!match(other)
			}) {
			lines = append(lines, "would remove: "+p.Path)
		}
	}

	if cleansDependencies(install.Packages, removals) {
		dependencies := dependencyNames(install.Packages)
		for _, run := range dependencyRuns(install.Packages) {
			lines = append(lines, "would run: "+strings.Join(append([]string{tools.Agnthub},
				registry.CleanArgs(dependencies, run)...), " "))
		}
	}

	if !everything(install.Packages, removals) {
		return nil, lines, nil
	}

	plan, err := r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force)
	if err != nil {
		return nil, lines, err
	}

	for _, harness := range plan.Plans {
		config = append(config, harness.Changes...)
	}

	return config, lines, nil
}

// fromPlugin reports whether p comes from a repository of hepos's own skills,
// which an earlier hep installed.
func fromPlugin(p gateway.Package) bool {
	_, path, ok := strings.Cut(strings.TrimSuffix(p.Source, ".git"), "/github.com/")

	return ok && p.Kind != registry.KindAgent && registry.OwnSkills("github.com/"+path)
}

// ownSkillsOf are the receipts, one for each place, of hepos's own skills that
// removeOwnSkills would take away for target.
func (r *gatewayRun) ownSkillsOf(target string) ([]gateway.Package, error) {
	packages, err := r.registryPackages()
	if err != nil {
		return nil, err
	}

	if packages, err = r.stoppedRuns(packages); err != nil {
		return nil, err
	}

	var (
		found   []gateway.Package
		replace = r.replacedSkills(packages, []string{target})
	)

	for _, p := range packages {
		if !replace(p) || !registry.Exists(p.Path) || recordedAt(found, p.Path) {
			continue
		}

		proof, err := r.skillProof(p.Name, p.Source, packages)
		if err != nil {
			return nil, err
		}

		if r.ownPlaced(p) && !proof.throughCopy(p) {
			if proof.foreign == "" && proof.stays(p) == "" {
				found = append(found, p)
			}
		} else if proof.copy != nil && copyStays(*proof.copy, proof.skills) == "" && !slices.ContainsFunc(packages,
			func(other gateway.Package) bool {
				return skillReceipt(other, p.Name, p.Source) && other.Kind == registry.KindSkill && !replace(other)
			}) {
			found = append(found, p)
		}
	}

	return found, nil
}

// replacedSkills matches the receipts of hepos's own skills that would be a
// second copy beside the plugin of targets: theirs, those in a directory they
// read, and, when that is ~/.agents/skills, every other tool's of that skill, as
// the shared copy stays while one uses it.
func (r *gatewayRun) replacedSkills(packages []gateway.Package, targets []string) func(gateway.Package) bool {
	read, named := r.readBy(targets), inTargets(targets)

	return func(p gateway.Package) bool {
		return p.Kind == registry.KindSkill && fromPlugin(p) && len(targets) > 0 &&
			(named(p) || read(p.Path) || slices.ContainsFunc(packages, func(shared gateway.Package) bool {
				return shared.Kind == gateway.PackageSkillCopy && shared.Name == p.Name && shared.Source == p.Source &&
					read(shared.Path)
			}))
	}
}

// readBy reports whether one of targets reads the skill at a path.
func (r *gatewayRun) readBy(targets []string) func(path string) bool {
	var dirs []string
	for _, target := range targets {
		dirs = append(dirs, r.skillDirs(target)...)
	}

	return func(path string) bool {
		return path != "" && slices.ContainsFunc(dirs, func(dir string) bool {
			return registry.SamePlace(filepath.Join(dir, filepath.Base(path)), path)
		})
	}
}

// removeOwnSkills removes, by hep's receipts, hepos's own skills an earlier hep
// installed where targets read them: the hepos plugin brings them there. removed
// names them; notes are the other tools that lose one with that, and the copies
// that stay and why. The caller holds the gateway lock.
func (r *gatewayRun) removeOwnSkills(ctx context.Context, targets []string) (removed, notes []string, err error) {
	if len(targets) == 0 {
		return nil, nil, nil
	}

	packages, err := r.registryPackages()
	if err != nil {
		return nil, nil, err
	}

	var (
		match  = r.replacedSkills(packages, targets)
		result = &registryUninstall{}
	)

	if slices.ContainsFunc(packages, match) {
		if result, err = r.removeReceipts(ctx, match, false); err != nil {
			return nil, nil, err
		}

		if packages, err = r.registryPackages(); err != nil {
			return nil, nil, err
		}
	}

	stay, notes, err := r.pluginSkillsLeft(targets, packages, match)
	if err != nil {
		return nil, nil, err
	}

	for _, entry := range result.removed {
		if !slices.Contains(removed, entry.Name) {
			removed = append(removed, entry.Name)
		}

		others := slices.DeleteFunc(slices.Clone(entry.Harnesses), func(harness string) bool {
			return slices.Contains(targets, harness)
		})
		if len(others) > 0 && !slices.Contains(stay, entry.Name) {
			notes = append(notes, "hepos's own skill "+entry.Name+" is out of "+
				strings.Join(harnessNames(others), ", ")+" too: tools with the hepos plugin read the same copy")
		}
	}

	// A copy that stays has its one note.
	for _, why := range slices.Concat(result.kept, result.shared) {
		if !slices.ContainsFunc(stay, func(name string) bool {
			return strings.HasPrefix(why, "skill "+name+" ") || strings.HasPrefix(why, "skill "+name+"'s ")
		}) {
			notes = append(notes, why)
		}
	}

	return removed, notes, nil
}

// pluginSkillsLeft names each copy of hepos's own skills that is still there
// beside the plugin's: the ones hep has a receipt for (stay has their names), with
// why hep left it and how to remove it, and the ones the targets read that hep has
// none for (hepos-…).
func (r *gatewayRun) pluginSkillsLeft(
	targets []string, packages []gateway.Package, match func(gateway.Package) bool,
) (stay, notes []string, err error) {
	var (
		seen []string
		read = r.readBy(targets)
	)

	for _, p := range packages {
		if !fromPlugin(p) || !read(p.Path) && !match(p) {
			continue
		}

		resolved, err := filepath.EvalSymlinks(p.Path)
		if err != nil || slices.Contains(seen, resolved) {
			continue
		}

		why, err := r.whyLeft(p, packages)
		if err != nil {
			return nil, nil, err
		}

		stay, seen = append(stay, p.Name), append(seen, resolved)
		notes = append(notes, "hepos's own skill "+p.Name+" stays in "+r.home(p.Path)+" beside the plugin's: "+why)
	}

	for _, target := range targets {
		for _, dir := range r.skillDirs(target) {
			// A directory that is not there has none.
			entries, _ := os.ReadDir(dir) //nolint:errcheck // Nothing to name either.

			for _, entry := range entries {
				path := filepath.Join(dir, entry.Name())

				resolved, err := filepath.EvalSymlinks(path)
				if err != nil || !strings.HasPrefix(entry.Name(), "hepos-") || slices.Contains(seen, resolved) ||
					!registry.Exists(filepath.Join(path, "SKILL.md")) || recordedAt(packages, path) ||
					recordedAt(packages, resolved) {
					continue
				}

				seen = append(seen, resolved)
				notes = append(notes, r.alsoThere(entry.Name(), path))
			}
		}
	}

	return stay, notes, nil
}

// whyLeft says why hep left the skill of receipt p where it is, and how to remove
// it.
func (r *gatewayRun) whyLeft(p gateway.Package, packages []gateway.Package) (string, error) {
	if p.Kind == gateway.PackageDependency {
		return "an agent requires it", nil
	}

	proof, err := r.skillProof(p.Name, p.Source, packages)
	if err != nil {
		return "", err
	}

	why := "hep could not remove it"

	switch {
	case proof.foreign != "":
		why = proof.foreign
	case p.Pending:
		why = "hep's install of it did not finish"
	case p.Kind == gateway.PackageSkillCopy && copyStays(p, proof.skills) != "",
		p.Kind == registry.KindSkill && proof.stays(p) != "":
		why = "it changed since hep installed it"
	}

	path := r.home(p.Path)
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		path = "~/" + shellWord(rest)
	} else {
		path = shellWord(path)
	}

	return why + "; remove it with `rm -r " + path + "`", nil
}

// skillDirs are the directories target reads user skills from.
func (r *gatewayRun) skillDirs(target string) []string {
	id, profile := gateway.ParseTarget(target)
	dirs := gateway.UserSkillDirs(r.env.Source, id, profile)

	if shared, err := gateway.SharedSkills(r.env.Source); err == nil && !registry.HasOwnSkills(r.env.Source, id) {
		dirs = append(dirs, shared)
	}

	return dirs
}

// strangers are the action's skill in the directories of harness's own, besides
// where hep places it, that hep has no receipt for.
func (r *gatewayRun) strangers(a registryAction, harness string, packages []gateway.Package) []string {
	id, profile := gateway.ParseTarget(harness)

	var found []string

	for _, dir := range gateway.UserSkillDirs(r.env.Source, id, profile) {
		path := filepath.Join(dir, registry.SkillDir(a.Name))
		if path != a.own[harness] && registry.Exists(path) && !recordedAt(packages, path) &&
			!registry.LinksTo(path, a.copyPath) && !registry.Aliases(path, a.copyPath) {
			found = append(found, path)
		}
	}

	return found
}

func recordedAt(packages []gateway.Package, path string) bool {
	return slices.ContainsFunc(packages, func(p gateway.Package) bool { return p.Path == path })
}

// alsoThere says that skill name has a second copy at path hep does not know.
func (r *gatewayRun) alsoThere(name, path string) string {
	return name + " is also in " + r.home(path) + ", not from hep; remove one of them"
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
