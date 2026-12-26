package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

type installFlags struct {
	envName, auth, scope string
	harnesses            []string
	// ompProfiles are the --omp-profile names, or "all".
	ompProfiles              []string
	makeDefault, dryRun, yes bool
	// defaultGiven is whether --make-default was given, with either value.
	defaultGiven    bool
	force, keyStdin bool
	// openCodeKeyFile accepts OpenCode's plaintext key file.
	openCodeKeyFile bool
	// noPlugin sets up the models alone.
	noPlugin bool
	// noBrain leaves out the offer to set up Brain afterwards.
	noBrain bool
}

func installCommand(env *Env) *cobra.Command {
	var flags installFlags

	command := &cobra.Command{
		Use:   "install",
		Short: "Set up hepos in your coding tools: models, tools and skills",
		Long: "Asks which of your coding tools to set up, then gives each your hepos models and the hepos plugin, " +
			"which brings hepm and hepos's skills. Your own settings stay, and `hep uninstall` puts everything back. " +
			"Run it again to update.",
		Args: onlySetup("install", "hep install sets up everything now"),
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return refuseOverrides(env, cmd, "hep install writes harness configuration that runs hep later without "+
				"this environment, with the compiled --env hosts")
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags.defaultGiven = cmd.Flags().Changed("make-default")

			asked, err := runInstall(cmd.Context(), env, cmd, flags)
			if err == nil && asked && !flags.noBrain && !flags.noPlugin {
				offerBrain(env, cmd, flags.envName)
			}

			return err
		},
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil, "Set up only these tools: "+installIDs())
	addOMPProfileFlag(f, &flags.ompProfiles, "omp profile to set up (repeatable; \"default\", or \"all\")")
	f.BoolVar(&flags.yes, "yes", false, "Do not ask; without --harness, set up every tool you did not leave out")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Show the changes and make none")
	f.BoolVar(&flags.noBrain, "no-brain", false, "Do not offer hepos Brain for this repository")
	addHiddenInstallFlags(f, &flags)

	return command
}

// addHiddenInstallFlags adds what repair instructions and scripts need and
// `hep install --help` leaves out. A tool keeps what it has from an earlier run
// where --auth, --make-default or --scope is not given.
func addHiddenInstallFlags(f *pflag.FlagSet, flags *installFlags) {
	f.StringVar(&flags.auth, "auth", "",
		"How tools reach your models: login (each signs in to hepos; a new tool's default) or key (a hep_ key)")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep_ key from stdin")
	f.BoolVar(&flags.openCodeKeyFile, "opencode-key-file", false,
		"Let OpenCode, which cannot run a key helper, read the key from a plaintext mode-0600 file")
	f.BoolVar(&flags.makeDefault, "make-default", false,
		"Codex: make hepos the default provider instead of a codex --profile profile")
	f.StringVar(&flags.scope, "scope", "",
		"Claude Code settings scope: user (~/.claude; the default) or project (.claude/settings.local.json here)")
	f.BoolVar(&flags.force, "force", false, "Overwrite what you changed since hep wrote it")
	f.BoolVar(&flags.noPlugin, "no-plugin", false, "Set up the models of the --harness tools and nothing else")

	hide(f, "auth", "key-stdin", "opencode-key-file", "make-default", "scope", "force", "no-plugin")
}

func hide(f *pflag.FlagSet, names ...string) {
	for _, name := range names {
		f.Lookup(name).Hidden = true
	}
}

// onlySetup refuses the arguments install and uninstall used to take, without
// repeating them: a person may have pasted a secret there.
func onlySetup(verb, now string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) > 0 {
			return exit.New(exit.Usage, now+"; run `hep "+verb+"`")
		}

		return nil
	}
}

// installIDs are the --harness values `hep install` sets up.
func installIDs() string {
	var ids []string

	for _, harness := range gateway.Harnesses() {
		if harness.Plan != nil || harness.PluginOnly {
			ids = append(ids, harness.ID)
		}
	}

	return strings.Join(ids, ", ")
}

// check refuses invalid flag combinations before anything is asked.
func (flags installFlags) check(env *Env) error {
	if flags.auth != "" && flags.auth != gateway.AuthKey && flags.auth != gateway.AuthLogin {
		return exit.New(exit.Usage, "--auth must be key or login")
	}

	if flags.auth == gateway.AuthLogin && flags.keyStdin || flags.auth != gateway.AuthKey && flags.openCodeKeyFile {
		return exit.New(exit.Usage, "--key-stdin and --opencode-key-file need --auth key")
	}

	if flags.scope != "" && flags.scope != gateway.ScopeUser && flags.scope != gateway.ScopeProject {
		return exit.New(exit.Usage, "--scope must be user or project")
	}

	if flags.noPlugin && len(flags.harnesses) == 0 {
		return exit.New(exit.Usage, "--no-plugin sets up the models of the tools --harness names; name them")
	}

	for _, name := range flags.harnesses {
		if _, ok := gateway.LookupHarness(strings.TrimSpace(name)); !ok {
			return exit.New(exit.Usage, "unknown harness; choose from "+installIDs())
		}
	}

	if err := checkOMPProfiles(flags.ompProfiles); err != nil {
		return err
	}

	// A key typed in a terminal echoes, and prompt answers would share its lines.
	if flags.keyStdin && env.Terminal != nil && env.Terminal(env.Stdin) {
		return exit.New(exit.Usage, "--key-stdin reads a piped key (hep install ... --key-stdin < key.txt); "+
			"in a terminal leave it out and paste the key at the no-echo prompt")
	}

	return nil
}

// authOf is how a tool with install (nil for none) reaches the models: --auth,
// else as it does already.
func (flags installFlags) authOf(install *gateway.Install) string {
	switch {
	case flags.auth != "":
		return flags.auth
	case install != nil && install.Auth == gateway.AuthKey:
		return gateway.AuthKey
	}

	return gateway.AuthLogin
}

// openCodeAllowed: --auth key gives OpenCode a key file only with
// --opencode-key-file. One that has it already keeps it.
func (flags installFlags) openCodeAllowed() bool {
	return flags.auth != gateway.AuthKey || flags.openCodeKeyFile
}

// pluginInstall is how to install the hepos plugin in each tool.
const pluginInstall = "https://github.com/hepdevorg/hep-plugins#install"

// elsewhere is what hep says of a tool it does not set up.
func elsewhere(harness gateway.Harness) string {
	return harness.Name + ": install the hepos plugin yourself: " + pluginInstall
}

// modelsLater says of a tool that it gets no hepos models yet, which is no fault;
// "" of any other.
func modelsLater(harness gateway.Harness) string {
	if !harness.ModelsLater {
		return ""
	}

	return "hepos models are not in " + harness.Name + " yet"
}

// noModelsYet follows a tool's state in a list.
func (t *tool) noModelsYet() string {
	if !t.ModelsLater {
		return ""
	}

	return ", no hepos models yet"
}

// installable is why hep cannot set up d; nil when it can.
func installable(d gateway.Detected, auth string) error {
	switch {
	case d.Plan == nil && !d.PluginOnly:
		return exit.New(exit.Blocked, elsewhere(d.Harness))
	case !d.Found:
		return exit.New(exit.NotFound, d.Name+" ("+d.Binary+") is not on PATH")
	case d.PluginOnly && d.MinPlugin == (gateway.Version{}):
		return nil
	case !d.Known:
		return exit.New(exit.Blocked, "could not read "+d.Name+"'s version (`"+d.Binary+" --version`)")
	case d.PluginOnly:
		if d.Version.Less(d.MinPlugin) {
			return exit.New(exit.Blocked, fmt.Sprintf("%s %s is too old; hep needs %s or later",
				d.Name, d.Version, d.MinPlugin))
		}
	case !d.Supports(auth):
		return exit.New(exit.Blocked, fmt.Sprintf("%s %s is too old; hep needs %s or later",
			d.Name, d.Version, d.Min(auth)))
	}

	return nil
}

// runInstall sets up the tools the flags or the person choose, and reports
// whether a person answered.
func runInstall(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) (asks bool, err error) {
	if err = flags.check(env); err != nil {
		return false, err
	}

	run, err := newGatewayRun(env, cmd, flags.envName)
	if err != nil {
		return false, err
	}

	// With --json nothing prompts or opens a browser.
	run.unattended = jsonOutput(cmd)

	if flags.scope == gateway.ScopeProject {
		if err = run.service.CheckProjectScope(); err != nil {
			return false, err
		}
	}

	named := len(flags.harnesses) > 0
	asks = run.interactive() && !flags.yes

	if !named && !flags.yes && !asks {
		return false, exit.New(
			exit.Usage,
			"name the tools with --harness, use --yes for every one, or run in a terminal "+
				"to pick them",
		)
	}

	s := &setup{gatewayRun: run, flags: flags}

	tools, notes, err := s.candidates(ctx)
	if err != nil {
		return false, err
	}

	if tools, err = s.prepare(ctx, tools); err != nil {
		return false, err
	}

	var left []string

	switch {
	case named:
	case asks:
		if tools, left, err = s.pick(ctx, tools, notes); err != nil {
			return false, err
		}
	default:
		if tools, err = s.skipLeftOut(tools, notes); err != nil {
			return false, err
		}
	}

	if err = s.sharedOMPDir(tools); err != nil {
		return false, err
	}

	s.printWarnings(tools)

	for _, t := range tools {
		if what := t.replaces(); what != "" {
			fmt.Fprintln(s.errOut(), "hep: "+s.label(t.Harness, t.Profile)+": replaces "+what)
		}
	}

	rules, err := s.missingBrainRules(tools)
	if err != nil {
		return false, err
	}

	cache, err := s.offersCacheHour(tools)
	if err != nil {
		return false, err
	}

	if flags.dryRun {
		s.noteBrainRules(rules)
		s.noteCacheHour(cache)

		return false, s.report(tools, false)
	}

	agreed := false

	if pending := slices.ContainsFunc(tools, (*tool).pending); asks && (pending || rules || cache) {
		if err = s.confirmSetUp(ctx, tools, named, rules, cache); err != nil {
			return false, err
		}

		agreed, s.cacheHour = rules, cache
	}

	if !agreed {
		s.noteBrainRules(rules)
	}

	if err = s.remember(tools, left); err != nil {
		return false, err
	}

	signedIn, err := s.signInFor(ctx, tools)
	if err != nil {
		return false, err
	}

	// A sign-in made just now is the first to say who pays.
	if !s.cacheHour {
		if cache, err = s.offersCacheHour(tools); err != nil {
			return false, err
		}

		s.noteCacheHour(cache)
	}

	for _, t := range tools {
		if err = ctx.Err(); err != nil {
			t.err = err
		}

		if t.err == nil {
			t.err = s.setUp(ctx, t, agreed)
		}
	}

	s.replaceSkills(ctx, tools)

	return asks, s.report(tools, signedIn)
}

// ---------------------------------------------------------------- choosing

// candidates are the tools this run can set up: the --harness ones, else
// every one found, with notes about those hep leaves to the person.
func (s *setup) candidates(ctx context.Context) (tools []*tool, notes []string, err error) {
	detected := s.service.Detect(ctx)
	seen := map[string]bool{}

	// refused is why hep cannot set d up.
	add := func(d gateway.Detected) (refused, err error) {
		targets, err := s.targets(ctx, d)
		if err != nil {
			return nil, err
		}

		for _, d := range targets {
			if seen[d.Target()] {
				continue
			}

			seen[d.Target()] = true

			install, err := s.record(gateway.ProductGateway, d.Target())
			if err != nil {
				return nil, err
			}

			if refused = installable(d, s.flags.authOf(install)); refused != nil {
				return refused, nil
			}

			t, err := s.tool(ctx, d)
			if err != nil {
				return nil, err
			}

			tools = append(tools, t)
		}

		return nil, nil
	}

	for _, name := range s.flags.harnesses {
		harness, _ := gateway.LookupHarness(strings.TrimSpace(name))
		d := detected[slices.IndexFunc(detected, func(d gateway.Detected) bool { return d.ID == harness.ID })]

		refused, err := add(d)
		if err = errors.Join(refused, err); err != nil {
			return nil, nil, err
		}

		if s.flags.noPlugin && d.Plan == nil {
			only := first(modelsLater(d.Harness), d.Name+" runs only its own models")

			return nil, nil, exit.New(exit.Blocked, only+"; leave out --no-plugin")
		}

		if d.ID == openCode && !s.flags.openCodeAllowed() {
			return nil, nil, errOpenCodeOptIn
		}
	}

	if len(s.flags.harnesses) > 0 {
		if len(s.flags.ompProfiles) > 0 &&
			!slices.ContainsFunc(tools, func(t *tool) bool { return t.ID == ompHarness }) {
			return nil, nil, exit.New(exit.Usage, "--omp-profile names omp profiles; add omp to --harness")
		}

		return tools, nil, nil
	}

	for _, d := range detected {
		if !d.Found {
			continue
		}

		if s.flags.yes && d.ID == openCode && !s.flags.openCodeAllowed() {
			notes = append(notes, errOpenCodeOptIn.Error())

			continue
		}

		refused, err := add(d)
		if err != nil {
			return nil, nil, err
		}

		if refused != nil {
			notes = append(notes, refused.Error())
		}
	}

	if len(tools) == 0 {
		return nil, nil, exit.New(exit.NotFound, strings.Join(
			append([]string{"no tool hep sets up is on PATH (" + installIDs() + ")"}, notes...), "\n"))
	}

	return tools, notes, nil
}

// skipLeftOut is tools without the ones the person left out before. Where hep
// would replace what the person may miss, the plugin stays as it is and the tool
// gets its models alone; one that another environment has is left to it. It names
// them all.
func (s *setup) skipLeftOut(tools []*tool, notes []string) ([]*tool, error) {
	for _, note := range notes {
		fmt.Fprintln(s.errOut(), "hep: "+note)
	}

	out, err := s.service.LeftOut(s.profile)
	if err != nil {
		return nil, err
	}

	var (
		skipped []string
		taken   bool
	)

	tools = slices.DeleteFunc(tools, func(t *tool) bool {
		name, what := s.label(t.Harness, t.Profile), t.replaces()

		switch {
		case slices.Contains(out, t.Target()):
			skipped = append(skipped, name)

			return true
		case t.taken:
			taken = true

			fmt.Fprintln(s.errOut(), "hep: "+name+" skipped: "+t.err.Error())

			return true
		case what != "":
			fmt.Fprintf(s.errOut(), "hep: %s: plugin skipped: hep would replace %s; to do that, run `%s`\n", name, what,
				s.setUpCommand(t.ID, t.Profile))
			t.leavePlugin()
		}

		return false
	})

	if len(skipped) > 0 {
		fmt.Fprintln(s.errOut(), "hep: left out, as you chose before: "+strings.Join(skipped, ", ")+
			"; name one with --harness to set it up")
	}

	if len(tools) == 0 && !taken {
		return nil, exit.New(exit.NotFound, "no tool left to set up")
	}

	return tools, nil
}

// pick asks which tools to set up; left are the targets the person unticked, not
// those hep listed unticked.
func (s *setup) pick(ctx context.Context, tools []*tool, notes []string) (chosen []*tool, left []string, err error) {
	out, err := s.service.LeftOut(s.profile)
	if err != nil {
		return nil, nil, err
	}

	choices := &multiSelect{
		title:   "Set up " + heposPlace(s.profile) + " in:",
		noun:    "tool",
		footer:  strings.Join(notes, "\n"),
		choices: make([]choice, len(tools)),
		refuse:  func(i int) error { return tools[i].err },
	}

	inOMP := slices.ContainsFunc(tools, func(t *tool) bool { return t.ID == ompHarness && t.state != stateNew })

	active, err := gateway.ActiveOMPProfile(s.env.Source)
	if err != nil {
		return nil, nil, err
	}

	for i, t := range tools {
		wanted := !slices.Contains(out, t.Target()) && !t.edited && t.err == nil && t.replaces() == ""

		if t.ID == ompHarness && t.state == stateNew && (inOMP || t.Profile != active) &&
			len(s.flags.ompProfiles) == 0 {
			wanted = false
		}

		choices.choices[i] = choice{
			label: s.label(t.Harness, t.Profile), state: t.word(), mark: stateMarks[t.state], ticked: wanted,
		}
	}

	offered := slices.Clone(choices.choices)

	picked, err := s.env.pick(ctx, s.errOut(), choices)
	if err != nil {
		return nil, nil, err
	}

	for i, t := range tools {
		switch {
		case slices.Contains(picked, i):
			chosen = append(chosen, t)
		case offered[i].ticked:
			left = append(left, t.Target())
		}
	}

	return chosen, left, nil
}

// heposPlace is hepos as a title names its environment.
func heposPlace(profile gateway.Profile) string {
	if profile.Name == gateway.DefaultEnv {
		return "hepos"
	}

	return "hepos " + strings.ToUpper(profile.Name)
}

// remember stores the tools left out for the next runs, and forgets that the
// chosen ones ever were.
func (s *setup) remember(chosen []*tool, left []string) error {
	unlock, err := s.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	targets := make([]string, len(chosen))
	for i, t := range chosen {
		targets[i] = t.Target()
	}

	return s.service.SetLeftOut(s.profile, targets, left)
}

// confirmSetUp says once what every tool gets, and asks. A no ends the run.
func (s *setup) confirmSetUp(ctx context.Context, tools []*tool, named, rules, cache bool) error {
	w := s.errOut()

	// The list shows them, unless --harness named the tools.
	if named {
		s.printRows(w, tools, false, (*tool).word)
	}

	var own []string

	for _, t := range tools {
		if t.Plan == nil {
			own = append(own, t.Name)
		}
	}

	gets := "Each tool gets your hepos models, tools (hepm) and skills."

	switch {
	case s.flags.noPlugin:
		gets = "Each tool gets your hepos models."
	case len(own) == len(tools):
		gets = "Each tool gets hepos's tools (hepm) and skills, and keeps its own models."
	case len(own) == 1:
		gets += " " + own[0] + " keeps its own models."
	case len(own) > 0:
		gets += " " + andList(own) + " keep their own models."
	}

	if slices.ContainsFunc(tools, (*tool).pending) {
		fmt.Fprintln(w, gets)
	}

	for _, t := range tools {
		if later := modelsLater(t.Harness); later != "" {
			fmt.Fprintln(w, "Note: "+later+".")
		}
	}

	if rules {
		fmt.Fprintln(w, "Claude Code will also read Brain without asking you each time.")
	}

	if cache {
		fmt.Fprintln(w, "Claude Code will also keep your conversation cached for an hour, not 5 minutes: pauses use "+
			"less of your Claude plan, sessions without any a little more.")
	}

	for _, t := range tools {
		if t.ID == claudeCode && t.models == nil {
			where := "in every session"
			if t.scope == gateway.ScopeProject {
				where = "in this project"
			}

			fmt.Fprintln(w, "Claude Code will use hepos instead of your claude.ai login, "+where+".")
		}
	}

	fmt.Fprint(w, "\nYour own settings stay. `hep uninstall` puts everything back.\n\n")

	ok, err := s.confirm(ctx, "Continue?")
	if err != nil {
		return err
	}

	if !ok {
		return exit.New(exit.OK, "cancelled; nothing was changed")
	}

	return nil
}

func (s *setup) sharedOMPDir(tools []*tool) error {
	home, err := s.service.Source.Home()
	if err != nil {
		return err
	}

	detected := make([]gateway.Detected, len(tools))
	for i, t := range tools {
		detected[i] = t.Detected
	}

	return gateway.SharedOMPDir(s.service.Source, home, detected)
}

// failures joins the tools' errors: the run ends with the first one's code.
func (s *setup) failures(tools []*tool) error {
	var errs []error

	for _, t := range tools {
		if t.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.label(t.Harness, t.Profile), t.err))
		}
	}

	return errors.Join(errs...)
}
