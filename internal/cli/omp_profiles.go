package cli

import (
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// ompHarness is omp's harness ID; hep installs into each omp profile apart.
const ompHarness = "omp"

// allOMPProfiles is the --omp-profile value for every omp profile.
const allOMPProfiles = "all"

// addOMPProfileFlag adds the repeatable --omp-profile.
func addOMPProfileFlag(f *pflag.FlagSet, into *[]string, usage string) {
	f.StringArrayVar(into, "omp-profile", nil, usage)
}

// checkOMPProfiles refuses an --omp-profile omp would refuse, and "all"
// next to a name.
func checkOMPProfiles(names []string) error {
	for _, name := range names {
		if name == allOMPProfiles {
			if len(names) > 1 {
				return exit.New(exit.Usage, "--omp-profile all takes every omp profile; leave out the others")
			}

			continue
		}

		if err := gateway.CheckOMPProfile(name); err != nil {
			return exit.New(exit.Usage, "--omp-profile: "+err.Error())
		}
	}

	return nil
}

// uninstallTargets are the install targets an uninstall names: each
// --harness, with omp narrowed to the --omp-profile ones (which alone name
// only omp). Empty is every install.
func uninstallTargets(harnesses, ompProfiles []string) ([]string, error) {
	if err := checkOMPProfiles(ompProfiles); err != nil {
		return nil, err
	}

	named := len(ompProfiles) > 0

	if slices.Contains(ompProfiles, allOMPProfiles) {
		ompProfiles = nil
	}

	if named && len(harnesses) == 0 {
		harnesses = []string{ompHarness}
	}

	targets := make([]string, 0, len(harnesses)+len(ompProfiles))

	for _, name := range harnesses {
		harness, ok := gateway.LookupHarness(strings.TrimSpace(name))
		if !ok {
			return nil, exit.New(exit.Usage, "unknown harness; choose from "+gateway.HarnessIDs())
		}

		if harness.ID != ompHarness || len(ompProfiles) == 0 {
			targets = append(targets, harness.ID)

			continue
		}

		for _, profile := range ompProfiles {
			targets = append(targets, gateway.Target(ompHarness, profile))
		}
	}

	if named && !slices.ContainsFunc(harnesses, func(name string) bool {
		harness, _ := gateway.LookupHarness(strings.TrimSpace(name))

		return harness.ID == ompHarness
	}) {
		return nil, exit.New(exit.Usage, "--omp-profile names omp profiles; add omp to --harness")
	}

	return targets, nil
}

// ompProfiles are omp's profiles, or the named ones, and the active one, which
// is always among all of them.
func (r *gatewayRun) ompProfiles(named []string) (profiles []string, active string, err error) {
	home, err := r.env.Source.Home()
	if err != nil {
		return nil, "", err
	}

	all, err := gateway.OMPProfiles(r.env.Source, home)
	if err != nil {
		return nil, "", err
	}

	if len(named) > 0 && named[0] != allOMPProfiles {
		for _, name := range named {
			if !slices.Contains(all, name) {
				return nil, "", exit.New(exit.NotFound, "--omp-profile names a profile omp does not have; run `omp "+
					"--profile <name>` once to create it, or pick from: "+strings.Join(all, ", "))
			}
		}

		return named, "", nil
	}

	if len(named) > 0 {
		return all, "", nil
	}

	if active, err = gateway.ActiveOMPProfile(r.env.Source); err != nil {
		return nil, "", err
	}

	if !slices.Contains(all, active) {
		all = append(all, active)
	}

	return all, active, nil
}
