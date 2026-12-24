package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// agnthub installs the skills an agent requires itself, one copy per directory:
// Claude Code's own, and ~/.agents/skills for every other tool. OpenCode and
// Cursor CLI read both, and the two can be of different versions, as agnthub
// never replaces the one it has. So hep keeps one copy in ~/.agents/skills, of
// the version installed last, and makes Claude Code's a link to it, as the skills
// CLI does for a skill installed by name.
//
// agnthub follows such a link, but knows neither that it needs the shared copy nor
// that hep changed a version. So hep takes both away while agnthub cleans up
// (detachDependencies): what no agent requires any more agnthub then forgets as
// gone, and what its lock still names hep puts back (attachDependencies).

// dependencyPair are the receipts, by index, of one skill in a harness's own
// directory and in the shared one.
type dependencyPair struct{ own, shared int }

// dependencyPairs finds the skills agnthub installed for agents in a harness's own
// directory that hep or agnthub also placed in the shared one, from one source.
func (r *gatewayRun) dependencyPairs(packages []gateway.Package) []dependencyPair {
	var pairs []dependencyPair

	for i, p := range packages {
		if p.Kind != gateway.PackageDependency || p.Path == "" {
			continue
		}

		copyPath, err := registry.SkillCopy(r.env.Source, p.Name)
		if err != nil || p.Path == copyPath {
			continue
		}

		shared := slices.IndexFunc(packages, func(other gateway.Package) bool {
			return (other.Kind == gateway.PackageDependency || other.Kind == gateway.PackageSkillCopy) &&
				!other.Pending && other.Name == p.Name && other.Path == copyPath &&
				strings.TrimPrefix(other.Source, "https://") == strings.TrimPrefix(p.Source, "https://")
		})
		if shared >= 0 {
			pairs = append(pairs, dependencyPair{own: i, shared: shared})
		}
	}

	return pairs
}

// joinDependencies makes one copy of each pair that is two, and returns the
// receipts. Two versions become the one installed last while neither changed
// since, if works then says the agents still install; without works they stay, and
// hep names them.
func (r *gatewayRun) joinDependencies(packages []gateway.Package, works func() bool) ([]gateway.Package, error) {
	packages = slices.Clone(packages)

	var errs []error

	for _, pair := range r.dependencyPairs(packages) {
		own, shared := &packages[pair.own], &packages[pair.shared]

		// Through a linked directory both are one.
		if registry.LinksTo(own.Path, shared.Path) || registry.Aliases(own.Path, shared.Path) {
			continue
		}

		// One that is gone has no tree.
		ownTree, ownErr := registry.TreeHash(own.Path)
		sharedTree, sharedErr := registry.TreeHash(shared.Path)

		if ownErr != nil || sharedErr != nil {
			continue
		}

		if ownTree != sharedTree {
			if works == nil || own.Hash != ownTree || shared.Hash != sharedTree {
				fmt.Fprintf(
					r.errOut(),
					"hep: skill %s is in %s and %s in two versions; remove the agents that need it and "+
						"add them again\n",
					own.Name,
					r.home(own.Path),
					r.home(shared.Path),
				)

				continue
			}

			// A skill installed by name stays at its approved version.
			ownWins := pair.own > pair.shared && shared.Kind == gateway.PackageDependency

			joined, err := joinVersions(own.Path, shared.Path, ownWins, works)
			if err != nil || !joined {
				errs = append(errs, err)

				continue
			}

			if ownWins {
				sharedTree, shared.Commit = ownTree, own.Commit
			} else {
				own.Commit = shared.Commit
			}
		} else if err := linkSkill(own.Path, shared.Path); err != nil {
			errs = append(errs, err)

			continue
		}

		own.Hash, own.Joined = sharedTree, true

		if shared.Kind == gateway.PackageDependency {
			shared.Hash, shared.Joined = sharedTree, true
		}
	}

	return packages, errors.Join(errs...)
}

// joinVersions makes the skill's two versions one, and both what they were unless
// works says so.
func joinVersions(own, shared string, ownWins bool, works func() bool) (joined bool, err error) {
	stash, err := os.MkdirTemp(filepath.Dir(shared), stashPrefix)
	if err != nil {
		return false, err
	}

	ownCopy, sharedCopy := filepath.Join(stash, "own"), filepath.Join(stash, "shared")

	if err = errors.Join(copySkill(own, ownCopy), copySkill(shared, sharedCopy)); err != nil {
		return false, errors.Join(err, os.RemoveAll(stash))
	}

	if ownWins {
		err = replaceSkill(shared, func(path string) error { return copySkill(ownCopy, path) })
	}

	if err == nil {
		err = linkSkill(own, shared)
	}

	if joined = err == nil && works(); !joined {
		err = errors.Join(
			err,
			replaceSkill(own, func(path string) error { return copySkill(ownCopy, path) }),
			replaceSkill(shared, func(path string) error { return copySkill(sharedCopy, path) }),
		)
	}

	return joined, errors.Join(err, os.RemoveAll(stash))
}

// detached is a joined skill's placement taken away while agnthub cleans up.
type detached struct {
	// stash is where the copy is meanwhile; empty for a link.
	stash string
	gateway.Package
}

// detachDependencies takes the joined skills away: the links, and the copies the
// person did not change, as agnthub keeps those.
func (r *gatewayRun) detachDependencies(packages []gateway.Package) (away []detached, err error) {
	for _, p := range packages {
		if p.Kind != gateway.PackageDependency || !p.Joined {
			continue
		}

		copyPath, err := registry.SkillCopy(r.env.Source, p.Name)
		if err != nil {
			return away, err
		}

		if registry.LinksTo(p.Path, copyPath) {
			away = append(away, detached{Package: p})

			continue
		}

		if tree, err := registry.TreeHash(p.Path); err != nil || tree != p.Hash {
			continue
		}

		stash, err := os.MkdirTemp(filepath.Dir(p.Path), stashPrefix)
		if err != nil {
			return away, err
		}

		away = append(away, detached{Package: p, stash: filepath.Join(stash, filepath.Base(p.Path))})
	}

	for _, d := range away {
		if d.stash == "" {
			err = errors.Join(err, os.Remove(d.Path))
		} else {
			err = errors.Join(err, os.Rename(d.Path, d.stash))
		}
	}

	return away, err
}

// attachDependencies puts back what agnthub's lock still names, deletes the rest,
// and returns the receipts without it.
func (r *gatewayRun) attachDependencies(away []detached, packages []gateway.Package) ([]gateway.Package, error) {
	if len(away) == 0 {
		return packages, nil
	}

	lock, lockErr := registry.ReadAgnthubLock(r.env.Source)

	var errs []error

	put := func(d detached) error {
		needed := lockErr != nil || lock.HasSkill(d.Name, "")

		if d.stash == "" {
			needed = lockErr != nil || lock.SkillHarness(d.Name, d.Path, registry.AgnthubHarness(claudeCode))
		}

		if !needed {
			packages = slices.DeleteFunc(packages, func(p gateway.Package) bool {
				return p.Kind == gateway.PackageDependency && p.Name == d.Name && p.Path == d.Path
			})
		}

		switch {
		case d.stash == "" && needed:
			copyPath, err := registry.SkillCopy(r.env.Source, d.Name)

			return errors.Join(err, placeLink(d.Path, d.Path, copyPath))
		case d.stash == "":
			return nil
		case needed:
			// A failed rename leaves the copy where the error says.
			if err := os.Rename(d.stash, d.Path); err != nil {
				return err
			}
		}

		return os.RemoveAll(filepath.Dir(d.stash))
	}

	for _, d := range away {
		errs = append(errs, put(d))
	}

	return packages, errors.Join(append(errs, lockErr)...)
}

// keepForAgents makes the copy of a skill installed by name, which no tool uses by
// name any more, the agents' that links of theirs need, and returns the receipts.
func (r *gatewayRun) keepForAgents(packages []gateway.Package) ([]gateway.Package, error) {
	packages = slices.Clone(packages)

	for _, pair := range r.dependencyPairs(packages) {
		own, shared := &packages[pair.own], &packages[pair.shared]

		if shared.Kind != gateway.PackageSkillCopy || !registry.LinksTo(own.Path, shared.Path) ||
			slices.ContainsFunc(packages, func(p gateway.Package) bool {
				return p.Kind == registry.KindSkill && p.Name == shared.Name && p.Source == shared.Source
			}) {
			continue
		}

		if err := registry.RemoveSkillLockEntry(r.env.Source, shared.Name, shared.Source, shared.Commit); err != nil {
			return nil, err
		}

		shared.Kind, shared.Joined = gateway.PackageDependency, true
	}

	return packages, nil
}

// stashPrefix names the directories hep holds a skill in while it moves it: hidden,
// so no tool reads them.
const stashPrefix = ".hep-"

// replaceSkill replaces what is at path with what place makes at the path it is
// given; when that fails, what was there stays.
func replaceSkill(path string, place func(path string) error) error {
	dir, err := os.MkdirTemp(filepath.Dir(path), stashPrefix)
	if err != nil {
		return err
	}

	placed, previous := filepath.Join(dir, "new"), filepath.Join(dir, "old")

	if err = place(placed); err == nil {
		if err = os.Rename(path, previous); err == nil {
			if err = os.Rename(placed, path); err != nil {
				if back := os.Rename(previous, path); back != nil {
					// It stays in dir, which the error names.
					return errors.Join(err, back)
				}
			}
		}
	}

	return errors.Join(err, os.RemoveAll(dir))
}

// linkSkill replaces the skill at path with a link to shared.
func linkSkill(path, shared string) error {
	return replaceSkill(path, func(placed string) error { return placeLink(placed, path, shared) })
}

// placeLink makes at path the link to shared that belongs at final.
func placeLink(path, final, shared string) error {
	dir, err := filepath.EvalSymlinks(filepath.Dir(final))
	if err != nil {
		return err
	}

	target, err := filepath.Rel(dir, shared)
	if err != nil {
		return err
	}

	return os.Symlink(target, path)
}

// copySkill copies the skill at from to path.
func copySkill(from, path string) error {
	if err := os.CopyFS(path, os.DirFS(from)); err != nil {
		return err
	}

	want, err := registry.TreeHash(from)
	if err != nil {
		return err
	}

	if got, err := registry.TreeHash(path); err != nil || got != want {
		return errors.Join(errors.New("could not copy "+from), err)
	}

	return nil
}
