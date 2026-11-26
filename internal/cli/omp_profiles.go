package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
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
			return exit.New(exit.Usage, "--omp-profile "+strconv.Quote(name)+": "+err.Error())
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
			return nil, exit.New(exit.Usage, "unknown harness; choose from omp, claude-code, codex, opencode, pi")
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

// expandProductOMP is expandOMP for product's installs in the environment.
func (r *gatewayRun) expandProductOMP(
	product string,
	selected []gateway.Detected,
	flags installFlags,
) ([]gateway.Detected, error) {
	installs, err := r.service.Installed(product, r.profile)
	if err != nil {
		return nil, err
	}

	return r.expandOMP(selected, installedTargets(installs), flags)
}

// pickState is a harness picker's state of harness id from states keyed by
// install target: an omp line lists each profile's.
func pickState(states map[string]string, id string) string {
	if state, ok := states[id]; ok {
		return state
	}

	var parts []string

	for _, target := range slices.Sorted(maps.Keys(states)) {
		if profile, ok := strings.CutPrefix(target, id+":"); ok {
			parts = append(parts, "profile "+profile+" "+states[target])
		}
	}

	return strings.Join(parts, "; ")
}

// expandOMP replaces omp in selected with one entry per omp profile to
// install into: the --omp-profile ones; with --yes or without a terminal the
// active profile (OMP_PROFILE); in a terminal every profile already holding
// the product (installed, its targets) and those picked from the rest.
func (r *gatewayRun) expandOMP(
	selected []gateway.Detected,
	installed []string,
	flags installFlags,
) ([]gateway.Detected, error) {
	at := slices.IndexFunc(selected, func(d gateway.Detected) bool { return d.ID == ompHarness })
	if at < 0 {
		if len(flags.ompProfiles) > 0 && len(flags.harnesses) > 0 {
			return nil, exit.New(exit.Usage, "--omp-profile names omp profiles; add omp to --harness")
		}

		return selected, nil
	}

	profiles, err := r.ompProfiles(installed, flags)
	if err != nil {
		return nil, err
	}

	expanded := make([]gateway.Detected, 0, len(selected)+len(profiles)-1)
	expanded = append(expanded, selected[:at]...)

	for _, profile := range profiles {
		expanded = append(expanded, selected[at].WithProfile(profile))
	}

	return append(expanded, selected[at+1:]...), nil
}

// ompProfiles are the omp profiles expandOMP installs into.
func (r *gatewayRun) ompProfiles(installed []string, flags installFlags) ([]string, error) {
	home, err := r.env.Source.Home()
	if err != nil {
		return nil, err
	}

	all, err := gateway.OMPProfiles(r.env.Source, home)
	if err != nil {
		return nil, err
	}

	if len(flags.ompProfiles) > 0 {
		if flags.ompProfiles[0] == allOMPProfiles {
			return all, nil
		}

		var chosen []string

		for _, name := range flags.ompProfiles {
			if !slices.Contains(all, name) {
				return nil, exit.New(exit.NotFound, "omp has no profile "+strconv.Quote(name)+"; run `omp --profile "+
					name+"` once to create it, or pick from: "+strings.Join(all, ", "))
			}

			if !slices.Contains(chosen, name) {
				chosen = append(chosen, name)
			}
		}

		return chosen, nil
	}

	active, err := gateway.ActiveOMPProfile(r.env.Source)
	if err != nil {
		return nil, err
	}

	if flags.yes || !r.interactive() {
		return []string{active}, nil
	}

	if !slices.Contains(all, active) {
		all = append(all, active)
	}

	var have, offer []string

	for _, profile := range all {
		if slices.Contains(installed, gateway.Target(ompHarness, profile)) {
			have = append(have, profile)
		} else {
			offer = append(offer, profile)
		}
	}

	if len(offer) == 0 || (len(all) == 1 && len(have) == 0) {
		return all, nil
	}

	picked, err := r.pickOMPProfiles(offer, have, active)
	if err != nil {
		return nil, err
	}

	return append(have, picked...), nil
}

// pickOMPProfiles is the multi-select of the omp profiles without the
// product (offer); the active one starts ticked. Profiles that have it
// (have) are updated too, so the pick may be empty only when there are some.
func (r *gatewayRun) pickOMPProfiles(offer, have []string, active string) ([]string, error) {
	ticked := make([]bool, len(offer))
	for i, profile := range offer {
		ticked[i] = profile == active
	}

	w := r.errOut()

	for {
		fmt.Fprintln(w, "Install into these omp profiles:")

		for i, profile := range offer {
			box := "[ ]"
			if ticked[i] {
				box = "[x]"
			}

			fmt.Fprintf(w, "  %d. %s %s\n", i+1, box, profile)
		}

		if len(have) > 0 {
			fmt.Fprintln(w, "  Already installed, updated too: "+strings.Join(have, ", "))
		}

		fmt.Fprint(w, "Type numbers to toggle (e.g. \"1 2\"), Enter to continue, q to cancel: ")

		line, err := r.env.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}

		answer := strings.TrimSpace(line)

		switch {
		case answer == "q" || (answer == "" && errors.Is(err, io.EOF) && line == ""):
			return nil, exit.New(exit.Usage, "cancelled; nothing was changed")
		case answer == "":
			var picked []string

			for i, profile := range offer {
				if ticked[i] {
					picked = append(picked, profile)
				}
			}

			if len(picked) == 0 && len(have) == 0 {
				fmt.Fprintln(w, "Tick at least one profile, or q to cancel.")

				continue
			}

			return picked, nil
		}

		for field := range strings.FieldsSeq(strings.ReplaceAll(answer, ",", " ")) {
			n, convErr := strconv.Atoi(field)
			if convErr != nil || n < 1 || n > len(offer) {
				fmt.Fprintln(w, "Numbers between 1 and", len(offer), "only.")

				continue
			}

			ticked[n-1] = !ticked[n-1]
		}
	}
}

// installedTargets are the targets of installs.
func installedTargets(installs []*gateway.Install) []string {
	targets := make([]string, 0, len(installs))
	for _, install := range installs {
		targets = append(targets, install.Target())
	}

	return targets
}
