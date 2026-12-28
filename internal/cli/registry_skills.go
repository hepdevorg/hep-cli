package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
	"github.com/hepdevorg/hep-cli/internal/style"
)

// artifactKinds are what `hep skills` manages, in the order it lists them.
var artifactKinds = []string{registry.KindSkill, registry.KindAgent}

// artifactNoun is kind in people's words: `--agent` names a tool, so an agent
// that a tool runs is a subagent.
func artifactNoun(kind string) string {
	if kind == registry.KindAgent {
		return "subagent"
	}

	return kind
}

// everySubagent is the --subagent that updates all of them.
const everySubagent = "all"

type artifactFlags struct {
	envName, auth                string
	harnesses, ompProfiles       []string
	yes, dryRun, force, keyStdin bool
}

// connection adds the flags that say where the Registry is and how hep reaches
// it.
func (flags *artifactFlags) connection(f *pflag.FlagSet) {
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringVar(&flags.auth, "auth", gateway.AuthLogin,
		"How the Registry is reached: login (hep's sign-in) or key (a hep_ key)")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep_ key from stdin")
	hide(f, "auth", "key-stdin")
}

// changes adds the flags of a command that changes what is installed.
func (flags *artifactFlags) changes(f *pflag.FlagSet) {
	f.BoolVarP(&flags.yes, "yes", "y", false, "Do not ask")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Show the changes and make none")
	f.BoolVar(&flags.force, "force", false, "Overwrite values of hep's you changed in agnthub's configuration")
	hide(f, "force")
}

func (flags *artifactFlags) tools(f *pflag.FlagSet, harness, profile string) {
	f.StringSliceVar(&flags.harnesses, "harness", nil, harness)
	addOMPProfileFlag(f, &flags.ompProfiles, profile)
}

func skillsCommand(env *Env) *cobra.Command {
	var flags artifactFlags

	root := &cobra.Command{
		Use:   "skills",
		Short: "Add, update and remove the skills and subagents your workspace approved, and publish skills",
		Long: "In a terminal, lists the skills and subagents your workspace approved in " + registryName +
			" and where each is installed: tick one to add it, untick one to remove it. Elsewhere it prints the list.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := startArtifacts(env, cmd, &flags, registry.KindSkill)
			if err != nil {
				return err
			}

			if !s.interactive() {
				return s.list(cmd.Context())
			}

			return s.browse(cmd.Context())
		},
	}

	flags.connection(root.Flags())
	root.AddCommand(skillsListCommand(env), skillsAddCommand(env), skillsUpdateCommand(env), skillsRemoveCommand(env),
		skillsPublishCommand(env))

	return root
}

func skillsListCommand(env *Env) *cobra.Command {
	var flags artifactFlags

	command := &cobra.Command{
		Use:   "list",
		Short: "List the approved and the installed skills and subagents",
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := startArtifacts(env, cmd, &flags, registry.KindSkill)
			if err != nil {
				return err
			}

			return s.list(cmd.Context())
		},
	}

	flags.connection(command.Flags())

	return command
}

func skillsAddCommand(env *Env) *cobra.Command {
	var (
		flags                    artifactFlags
		skills, subagents, tools []string
	)

	command := &cobra.Command{
		Use:   "add <name>... | add --subagent <name>",
		Short: "Install approved skills or subagents in your coding tools, or update them there",
		Long: "Installs each approved skill, or with --subagent each approved subagent (its name, or " +
			"owner/repo:name where several sources have the name) for your user. Without --harness it asks which " +
			"tools; without a terminal it takes the ones that have hepos. A tool that has it already gets the newest " +
			"approved version.\n\n" +
			"Preview: `hep skills add <owner/repo> --skill <name> --agent claude-code`, or --subagent instead of " +
			"--skill, installs one into this project's Claude Code configuration instead.",
		Args: func(cmd *cobra.Command, args []string) error {
			if intoProject(cmd) {
				return nil
			}

			_, _, err := artifactNames(args, subagents)

			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if intoProject(cmd) {
				return addToProject(env, cmd, flags, skills, subagents, tools, args)
			}

			kind, names, err := artifactNames(args, subagents)
			if err != nil {
				return err
			}

			s, err := startArtifactChange(env, cmd, &flags, kind)
			if err != nil {
				return err
			}

			return s.add(cmd.Context(), names)
		},
	}

	f := command.Flags()
	flags.connection(f)
	flags.changes(f)
	flags.tools(f, "Install into these tools: "+strings.Join(registry.SupportedHarnesses(registry.KindSkill), ", ")+
		"; a subagent into "+strings.Join(registry.SupportedHarnesses(registry.KindAgent), ", "),
		"omp profile to install into (repeatable; \"default\", or \"all\")")
	subagentFlag(f, &subagents, "Install this approved subagent instead of a skill (repeatable)")
	f.StringArrayVar(&skills, "skill", nil, "Project preview: the skill of <owner/repo> to install")
	f.StringArrayVar(&tools, "agent", nil, "Project preview: claude-code")

	return command
}

func skillsUpdateCommand(env *Env) *cobra.Command {
	var (
		flags     artifactFlags
		subagents []string
	)

	// named are the names to update; none for every one hep installed.
	named := func(args []string) (string, []string, error) {
		switch {
		case len(args) == 0 && len(subagents) == 0:
			return registry.KindSkill, nil, nil
		case len(args) == 0 && len(subagents) == 1 && subagents[0] == everySubagent:
			return registry.KindAgent, nil, nil
		default:
			return artifactNames(args, subagents)
		}
	}

	command := &cobra.Command{
		Use:   "update [name]...",
		Short: "Bring installed skills or subagents to the newest approved version",
		Long: "Updates the named skills, or every skill hep installed, in each tool that has them, to the newest " +
			"version your workspace approved. With --subagent it updates that subagent instead, and with --subagent " +
			"all every one hep installed.",
		Args: func(_ *cobra.Command, args []string) error {
			_, _, err := named(args)

			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, names, err := named(args)
			if err != nil {
				return err
			}

			s, err := startArtifactChange(env, cmd, &flags, kind)
			if err != nil {
				return err
			}

			return s.update(cmd.Context(), names)
		},
	}

	flags.connection(command.Flags())
	flags.changes(command.Flags())
	subagentFlag(command.Flags(), &subagents, "Update this subagent instead of a skill (repeatable), or \"all\"")

	return command
}

func skillsRemoveCommand(env *Env) *cobra.Command {
	var (
		flags     artifactFlags
		subagents []string
	)

	command := &cobra.Command{
		Use:   "remove <name>... | remove --subagent <name>",
		Short: "Remove skills or subagents hep installed",
		Long: "Removes the named skills, or the --subagent ones, from every tool hep installed them in, or from the " +
			"--harness ones, while they are still what hep installed. What you changed or put there yourself stays.",
		Args: func(_ *cobra.Command, args []string) error {
			_, _, err := artifactNames(args, subagents)

			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, names, err := artifactNames(args, subagents)
			if err != nil {
				return err
			}

			s, err := startArtifactChange(env, cmd, &flags, kind)
			if err != nil {
				return err
			}

			return s.remove(cmd.Context(), names)
		},
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	flags.changes(f)
	flags.tools(f, "Remove from only these tools", "omp profile to remove from (repeatable; \"default\", or \"all\")")
	subagentFlag(f, &subagents, "Remove this subagent instead of a skill (repeatable)")

	return command
}

func subagentFlag(f *pflag.FlagSet, subagents *[]string, usage string) {
	f.StringArrayVar(subagents, "subagent", nil, usage)
}

// artifactNames is what a command names: the skills in its arguments or the
// --subagent ones. It refuses what is no name without repeating it: one may be
// a pasted key.
func artifactNames(skills, subagents []string) (kind string, names []string, err error) {
	kind, names = registry.KindSkill, skills

	if len(subagents) != 0 {
		if len(skills) != 0 {
			return "", nil, exit.New(exit.Usage, "name skills, or subagents with --subagent, not both; to take a "+
				"subagent of a repository into this project, add --agent claude-code")
		}

		kind, names = registry.KindAgent, subagents
	}

	if len(names) == 0 {
		return "", nil, exit.New(exit.Usage, "name one or more skills, or a subagent with --subagent; `hep skills "+
			"list` shows them")
	}

	for _, name := range names {
		if !registry.ValidSelector(name) || strings.HasPrefix(name, gateway.ScopedKeyPrefix) {
			return "", nil, exit.New(exit.Usage, "give each "+artifactNoun(kind)+" by its name, or as owner/repo:name")
		}
	}

	return kind, names, nil
}

// artifactRun is one run of a `hep skills` command.
type artifactRun struct {
	*gatewayRun

	// kind is what the run works on; a list and the picker take each in turn
	// (of).
	kind string

	flags  *artifactFlags
	box    *registry.Toolbox
	client *registry.Client
	// key is the Registry's key in key mode, and stored whether it already is.
	key    []byte
	stored bool
}

// of is the run for kind.
func (s *artifactRun) of(kind string) *artifactRun {
	run := *s
	run.kind = kind

	return &run
}

// noun is the run's kind in people's words.
func (s *artifactRun) noun() string { return artifactNoun(s.kind) }

func startArtifacts(env *Env, cmd *cobra.Command, flags *artifactFlags, kind string) (*artifactRun, error) {
	if flags.auth != "" && flags.auth != gateway.AuthKey && flags.auth != gateway.AuthLogin {
		return nil, exit.New(exit.Usage, "--auth must be key or login")
	}

	if flags.keyStdin && flags.auth != gateway.AuthKey {
		return nil, exit.New(exit.Usage, "--key-stdin needs --auth key")
	}

	// A key typed in a terminal echoes, and prompt answers would share its lines.
	if flags.keyStdin && env.Terminal != nil && env.Terminal(env.Stdin) {
		return nil, exit.New(exit.Usage, "--key-stdin reads a piped key; in a terminal leave it out and paste the "+
			"key at the no-echo prompt")
	}

	for _, name := range flags.harnesses {
		if _, ok := gateway.LookupHarness(strings.TrimSpace(name)); !ok {
			return nil, exit.New(exit.Usage, "unknown harness; choose from "+
				strings.Join(registry.SupportedHarnesses(kind), ", "))
		}
	}

	if err := checkOMPProfiles(flags.ompProfiles); err != nil {
		return nil, err
	}

	run, err := newRegistryRun(env, cmd, flags.envName)
	if err != nil {
		return nil, err
	}

	run.unattended = jsonOutput(cmd)

	box, err := run.toolbox()

	return &artifactRun{gatewayRun: run, kind: kind, flags: flags, box: box}, err
}

// recordsHosts is why `hep skills` changes nothing with other hosts.
const recordsHosts = "hep skills records what it installs under the compiled --env hosts"

// startArtifactChange is startArtifacts for a command that changes what is
// installed.
func startArtifactChange(env *Env, cmd *cobra.Command, flags *artifactFlags, kind string) (*artifactRun, error) {
	if err := refuseOverrides(env, cmd, recordsHosts); err != nil {
		return nil, err
	}

	s, err := startArtifacts(env, cmd, flags, kind)
	if err != nil {
		return nil, err
	}

	if !flags.yes && !flags.dryRun && !s.interactive() {
		return nil, exit.New(
			exit.Usage,
			"nobody can be asked here, so nothing was changed; add --yes after the person "+
				"agreed, or --dry-run to see the changes",
		)
	}

	return s, nil
}

// connect prepares the requests to the Registry, on hep's sign-in or the key.
func (s *artifactRun) connect(ctx context.Context) error {
	s.client = &registry.Client{
		HTTP: s.service.HTTP, API: s.profile.Registry, UserAgent: "hep/" + versionString(),
		Holder: "hep's sign-in's access token",
		Remedy: "check `hep workspaces list --env " + s.profile.Name + "`",
	}

	if s.flags.auth == gateway.AuthKey {
		var err error
		if s.key, s.stored, err = s.gatewayKey(s.flags.keyStdin); err != nil {
			return err
		}

		s.client.Credential = func(context.Context, []byte) ([]byte, error) { return s.key, nil }
		s.client.Holder = "the key"
		s.client.Remedy = "create one in " + s.profile.KeysPage() + " and re-run with --auth key --key-stdin"

		return nil
	}

	// A dry run signs nobody in.
	signIn, err := s.registrySignIn(ctx, !s.flags.dryRun)
	if err != nil {
		return err
	}

	s.client.Credential = s.registryTokens(signIn)

	return nil
}

// useStoredKey lets the list use the Registry key hep has where it has no
// sign-in and nobody chose between them.
func (s *artifactRun) useStoredKey() error {
	if s.cmd.Flags().Changed("auth") {
		return nil
	}

	// One hep has but cannot use says so itself (connect).
	session, _, err := s.service.LoadSession(s.profile)
	if session != nil || err != nil && !errors.Is(err, credentials.ErrUnavailable) {
		return nil
	}

	_, found, err := s.storedKey()
	if found {
		s.flags.auth = gateway.AuthKey
	}

	return err
}

// ---------------------------------------------------------------- listing

// stateUnapproved is an installed artifact the workspace no longer approves.
const stateUnapproved = "not_approved"

var artifactStates = map[string]string{
	stateNew: "new", stateUpdate: "update", stateCurrent: "up to date", stateUnapproved: "no longer approved",
}

// artifactRow is one approved or installed artifact.
type artifactRow struct {
	// Entry is its newest approved version; without a Commit it has none.
	registry.Entry
	// installed are its receipts in the tools.
	installed []gateway.Package
	state     string
}

// version is the installed commit: one that is not the approved one, if the
// tools differ.
func (row artifactRow) version() string {
	version := ""

	for _, p := range row.installed {
		if version == "" || p.Commit != row.Commit {
			version = p.Commit
		}
	}

	return version
}

func (row artifactRow) tools() string {
	return strings.Join(harnessNames(receiptHarnesses(row.installed)), ", ")
}

// repoOf is the repository (host/owner/repo) a receipt's git URL at the
// Registry stands for.
func (s *artifactRun) repoOf(source string) string {
	return strings.TrimSuffix(strings.TrimPrefix(source, s.profile.RegistryGit+"/"), ".git")
}

// listing is what the Registry lists of kind; of one agent or skill it has under
// several spellings of its repository, the one hep installed from.
func (s *artifactRun) listing(ctx context.Context, kind string) ([]registry.Entry, error) {
	packages, err := s.registryPackages()
	if err != nil {
		return nil, err
	}

	return s.client.List(ctx, kind, func(e registry.Entry) int {
		near := 0

		for _, p := range packages {
			if p.Kind != kind || p.Name != e.Name || s.repoOf(p.Source) != e.Repo {
				continue
			}

			if near = max(near, 1); p.Commit == e.Commit {
				near = 2
			}
		}

		return near
	})
}

// entryOf is the entry receipt p is of, without a version.
func (s *artifactRun) entryOf(p gateway.Package) registry.Entry {
	return registry.Entry{Kind: p.Kind, Name: p.Name, Repo: s.repoOf(p.Source)}
}

// approved lists what the workspace approved, and what the Registry refuses
// with the reason. hepos's own skills come with the hepos plugin instead.
func (s *artifactRun) approved(ctx context.Context) ([]registry.Entry, error) {
	entries, err := s.listing(ctx, s.kind)

	return slices.DeleteFunc(entries, comesWithPlugin), err
}

func comesWithPlugin(e registry.Entry) bool {
	return e.Kind == registry.KindSkill && registry.OwnSkills(e.Repo)
}

func errOwnSkill(name string) error {
	return exit.New(exit.Blocked, name+" is one of hepos's own skills, which come with the hepos plugin; run "+
		"`hep install`")
}

// receipts are hep's of the run's kind, hepos's own skills left out.
func (s *artifactRun) receipts() ([]gateway.Package, error) {
	packages, err := s.registryPackages()

	return slices.DeleteFunc(slices.Clone(packages), func(p gateway.Package) bool {
		return p.Kind != s.kind || fromPlugin(p)
	}), err
}

// rows pairs entries with what hep installed, by name.
func (s *artifactRun) rows(entries []registry.Entry) ([]artifactRow, error) {
	receipts, err := s.receipts()
	if err != nil {
		return nil, err
	}

	packages, err := s.registryPackages()
	if err != nil {
		return nil, err
	}

	skills, err := registry.ReadSkillLock(s.env.Source)
	if err != nil {
		return nil, err
	}

	rows := make([]artifactRow, 0, len(entries))

	for _, e := range entries {
		if e.Refusal == nil {
			rows = append(rows, artifactRow{Entry: e, state: stateNew})
		}
	}

	for _, p := range receipts {
		entry := s.entryOf(p)

		i := slices.IndexFunc(rows, func(row artifactRow) bool { return row.Same(entry) })
		if i < 0 {
			rows = append(rows, artifactRow{Entry: entry, state: stateUnapproved})
			i = len(rows) - 1
		}

		row := &rows[i]
		row.installed = append(row.installed, p)

		switch {
		case row.Commit == "":
		case p.Commit != row.Commit || p.Pending || s.isDouble(p, packages, skills):
			row.state = stateUpdate
		case row.state == stateNew:
			row.state = stateCurrent
		}
	}

	slices.SortStableFunc(rows, func(a, b artifactRow) int {
		return strings.Compare(a.Name+" "+a.Repo, b.Name+" "+b.Repo)
	})

	return rows, nil
}

// everyRow is what the workspace approved or hep installed, one kind after the
// other.
func (s *artifactRun) everyRow(ctx context.Context) ([]artifactRow, error) {
	var all []artifactRow

	for _, kind := range artifactKinds {
		of := s.of(kind)

		entries, err := of.approved(ctx)
		if err != nil {
			return nil, err
		}

		rows, err := of.rows(entries)
		if err != nil {
			return nil, err
		}

		all = append(all, rows...)
	}

	return all, nil
}

type artifactRowReport struct {
	// Kind is skill or agent.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Source is the repository, host/owner/repo.
	Source      string `json:"source"`
	Description string `json:"description,omitempty"`
	// ApprovedVersion and InstalledVersion are commits; empty for none.
	ApprovedVersion  string `json:"approved_version,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	// Tools are the install targets that have it.
	Tools []string `json:"tools"`
	State string   `json:"state"`
}

type artifactListReport struct {
	Env     string              `json:"env"`
	Entries []artifactRowReport `json:"entries"`
}

// list prints the skills and the subagents.
func (s *artifactRun) list(ctx context.Context) error {
	if err := s.useStoredKey(); err != nil {
		return err
	}

	if err := s.connect(ctx); err != nil {
		return err
	}

	rows, err := s.everyRow(ctx)
	if err != nil {
		return err
	}

	if jsonOutput(s.cmd) {
		report := artifactListReport{Env: s.profile.Name, Entries: make([]artifactRowReport, 0, len(rows))}
		for _, row := range rows {
			report.Entries = append(report.Entries, artifactRowReport{
				Kind: row.Kind, Name: row.Name, Source: row.Repo, Description: row.Description,
				ApprovedVersion: row.Commit, InstalledVersion: row.version(), Tools: receiptHarnesses(row.installed),
				State: row.state,
			})
		}

		return printJSON(s.cmd, report)
	}

	w := s.out()

	for _, kind := range artifactKinds {
		if !slices.ContainsFunc(rows, func(row artifactRow) bool { return row.Kind == kind }) {
			fmt.Fprintln(w, s.nothingApproved(artifactNoun(kind)))
		}
	}

	arrow := " -> "
	if style.UTF8(s.env.Source) {
		arrow = " → "
	}

	names, repos := 0, 0
	for _, row := range rows {
		names, repos = max(names, len(row.Name)), max(repos, len(row.Repo))
	}

	for _, row := range rows {
		version := shortCommit(row.version())

		switch {
		case version == "":
			version = shortCommit(row.Commit)
		case row.Commit != "" && row.version() != row.Commit:
			version += arrow + shortCommit(row.Commit)
		}

		line := fmt.Sprintf("%s %-*s  %-8s  %-*s  %s  %s", s.mark(row.state), names, row.Name,
			artifactNoun(row.Kind), repos, row.Repo, version, artifactStates[row.state])
		if tools := row.tools(); tools != "" {
			line += " in " + tools
		}

		fmt.Fprintln(w, line)
	}

	fmt.Fprintln(w, "\n"+pluginSkillsNote)

	return nil
}

const pluginSkillsNote = "hepos's own skills are not listed: they come with the hepos plugin (`hep install`)."

// nothingApproved says so of noun, such as a skill.
func (s *artifactRun) nothingApproved(noun string) string {
	return "Your workspace has no approved " + noun + "s in " + registryName + " yet; approve some in " +
		s.profile.RegistryConsole + "."
}

// mark is state's icon for the output.
func (s *artifactRun) mark(state string) string {
	if state == stateUnapproved {
		return "!"
	}

	return stateMarks[state].in(style.UTF8(s.env.Source))
}

// ---------------------------------------------------------------- commands

// add installs the named artifacts, or updates them.
func (s *artifactRun) add(ctx context.Context, names []string) error {
	// Before anything changes: the skills CLI must be able to run.
	if err := s.box.Preflight(ctx); err != nil {
		return err
	}

	if err := s.connect(ctx); err != nil {
		return err
	}

	entries, err := s.listing(ctx, s.kind)
	if err != nil {
		return err
	}

	picked := make([]registry.Entry, 0, len(names))

	for i, name := range names {
		entry, err := s.named(entries, name, i, len(names))
		if err != nil {
			return err
		}

		if !slices.ContainsFunc(picked, entry.Same) {
			picked = append(picked, entry)
		}
	}

	picks, err := s.pickTools(ctx, picked)
	if err != nil {
		return err
	}

	return s.apply(ctx, artifactChange{picks: picks})
}

// named is the approved entry name number i of n selects. A name nothing
// matches is not repeated: it may be a pasted key.
func (s *artifactRun) named(entries []registry.Entry, name string, i, n int) (registry.Entry, error) {
	var (
		approved []registry.Entry
		refusal  *registry.Refusal
		plugin   bool
	)

	for _, e := range entries {
		switch {
		case !e.Matches(name):
		case comesWithPlugin(e):
			plugin = true
		case e.Refusal == nil:
			approved = append(approved, e)
		case refusal == nil:
			refusal = e.Refusal
		}
	}

	switch {
	case len(approved) == 1:
		return approved[0], nil
	case len(approved) > 1:
		labels := make([]string, len(approved))
		for i, e := range approved {
			labels[i] = e.Label()
		}

		return registry.Entry{}, exit.New(exit.Usage, "several sources have the "+s.noun()+" "+name+"; name one: "+
			strings.Join(labels, ", "))
	case refusal != nil:
		return registry.Entry{}, refusal
	case plugin:
		return registry.Entry{}, errOwnSkill(name)
	default:
		return registry.Entry{}, exit.New(exit.NotFound, nth(i, n)+" is no "+s.noun()+" your workspace approved; "+
			"`hep skills list --env "+s.profile.Name+"` shows them")
	}
}

// nth says which of n arguments number i is.
func nth(i, n int) string {
	if n == 1 {
		return "that name"
	}

	return fmt.Sprintf("name %d", i+1)
}

// update brings the named installed artifacts (none: every one) to their
// newest approved version, where they are.
func (s *artifactRun) update(ctx context.Context, names []string) error {
	receipts, err := s.receipts()
	if err != nil {
		return err
	}

	if len(receipts) == 0 && len(names) == 0 {
		return s.report(nil, nil, nil)
	}

	wanted, err := s.installedNamed(receipts, names)
	if err != nil {
		return err
	}

	if err = s.box.Preflight(ctx); err != nil {
		return err
	}

	if err = s.connect(ctx); err != nil {
		return err
	}

	entries, err := s.approved(ctx)
	if err != nil {
		return err
	}

	var picks []artifactPick

	for _, item := range wanted {
		i := slices.IndexFunc(entries, item.Same)

		switch {
		case i >= 0 && entries[i].Refusal == nil:
			picks = append(picks, artifactPick{Entry: entries[i]})
		case i >= 0 && len(names) > 0:
			return entries[i].Refusal
		case len(names) > 0:
			return exit.New(exit.NotFound, "your workspace no longer approves the "+s.noun()+" "+item.Name+
				"; nothing was changed")
		default:
			remove := "hep skills remove "
			if s.kind == registry.KindAgent {
				remove += "--subagent "
			}

			fmt.Fprintf(s.errOut(), "hep: your workspace no longer approves the %s %s; it stays as it is until "+
				"`%s`\n", s.noun(), item.Name, remove+item.Name)
		}
	}

	return s.apply(ctx, artifactChange{picks: picks})
}

// installedNamed are the installed artifacts names select, or every one without
// names, once each.
func (s *artifactRun) installedNamed(receipts []gateway.Package, names []string) ([]registry.Entry, error) {
	var installed []registry.Entry

	for _, p := range receipts {
		entry := s.entryOf(p)
		if !slices.ContainsFunc(installed, entry.Same) {
			installed = append(installed, entry)
		}
	}

	if len(names) == 0 {
		return installed, nil
	}

	var wanted []registry.Entry

	for i, name := range names {
		var matches []registry.Entry

		for _, e := range installed {
			if e.Matches(name) {
				matches = append(matches, e)
			}
		}

		switch {
		case len(matches) == 0:
			return nil, exit.New(exit.NotFound, nth(i, len(names))+" is no "+s.noun()+" hep installed for --env "+
				s.profile.Name)
		case len(matches) > 1:
			return nil, exit.New(exit.Usage, "several sources have the "+s.noun()+" "+name+"; name one: "+
				matches[0].Label()+", "+matches[1].Label())
		case !slices.ContainsFunc(wanted, matches[0].Same):
			wanted = append(wanted, matches[0])
		}
	}

	return wanted, nil
}

// remove removes the named artifacts from the --harness tools, else from every
// one hep installed them in.
func (s *artifactRun) remove(ctx context.Context, names []string) error {
	targets, err := uninstallTargets(s.flags.harnesses, s.flags.ompProfiles)
	if err != nil {
		return err
	}

	packages, err := s.registryPackages()
	if err != nil {
		return err
	}

	// hepos's own skills too: an earlier hep installed them.
	receipts := slices.DeleteFunc(slices.Clone(packages), func(p gateway.Package) bool { return p.Kind != s.kind })

	wanted, err := s.installedNamed(receipts, names)
	if err != nil {
		return err
	}

	here := inTargets(targets)

	for _, item := range wanted {
		if !slices.ContainsFunc(receipts, func(p gateway.Package) bool { return s.isEntry(p, item) && here(p) }) {
			return exit.New(exit.NotFound, "hep did not install the "+s.noun()+" "+item.Name+" in "+
				strings.Join(harnessNames(targets), ", "))
		}
	}

	return s.apply(ctx, artifactChange{remove: func(p gateway.Package) bool {
		return here(p) && slices.ContainsFunc(wanted, func(item registry.Entry) bool { return s.isEntry(p, item) })
	}})
}

// isEntry reports whether p is a receipt of e in a tool.
func (s *artifactRun) isEntry(p gateway.Package, e registry.Entry) bool {
	return e.Same(s.entryOf(p))
}

// browse is the list a person changes: ticking adds, unticking removes, and
// what stays ticked is updated.
func (s *artifactRun) browse(ctx context.Context) error {
	if err := refuseOverrides(s.env, s.cmd, recordsHosts); err != nil {
		return err
	}

	if err := s.box.Preflight(ctx); err != nil {
		return err
	}

	if err := s.connect(ctx); err != nil {
		return err
	}

	rows, err := s.everyRow(ctx)
	if err != nil {
		return err
	}

	if len(rows) == 0 {
		return exit.New(exit.NotFound, s.nothingApproved("skills or subagent"))
	}

	picked, err := s.env.pick(ctx, s.errOut(), s.shelf(rows))
	if err != nil {
		return err
	}

	var (
		added   []registry.Entry
		change  artifactChange
		removed []registry.Entry
	)

	for i, row := range rows {
		ticked := slices.Contains(picked, i)

		switch {
		case ticked && row.state == stateNew:
			added = append(added, row.Entry)
		case ticked && row.state == stateUpdate:
			change.picks = append(change.picks, artifactPick{Entry: row.Entry})
		case !ticked && len(row.installed) > 0:
			removed = append(removed, row.Entry)
		}
	}

	// Skills and subagents go to different tools.
	for _, kind := range artifactKinds {
		entries := slices.DeleteFunc(slices.Clone(added), func(e registry.Entry) bool { return e.Kind != kind })
		if len(entries) == 0 {
			continue
		}

		picks, err := s.of(kind).pickTools(ctx, entries)
		if err != nil {
			return err
		}

		change.picks = append(change.picks, picks...)
	}

	// Skills go first, also before an agent's update: an agent uses a skill that
	// is there, but the skills CLI would write over one the agent just brought.
	slices.SortStableFunc(change.picks, func(a, b artifactPick) int { return strings.Compare(b.Kind, a.Kind) })

	if len(removed) > 0 {
		change.remove = func(p gateway.Package) bool {
			return slices.ContainsFunc(removed, func(e registry.Entry) bool { return s.isEntry(p, e) })
		}
	}

	if len(change.picks) == 0 && change.remove == nil {
		fmt.Fprintln(s.out(), "Nothing to change.")

		return nil
	}

	return s.apply(ctx, change)
}

// shelf is the picker over rows.
func (s *artifactRun) shelf(rows []artifactRow) *multiSelect {
	m := &multiSelect{
		title: "Skills and subagents your workspace approved (" + heposPlace(s.profile) + "):",
		noun:  "skill or subagent", choices: make([]choice, len(rows)), allowNone: true, footer: pluginSkillsNote,
	}

	for i, row := range rows {
		label := row.Name
		if slices.ContainsFunc(
			rows,
			func(other artifactRow) bool {
				return other.Kind == row.Kind && other.Name == row.Name && other.Repo != row.Repo
			},
		) {
			label = row.Label()
		}

		state := fmt.Sprintf("%-8s  %s", artifactNoun(row.Kind), artifactStates[row.state])
		if tools := row.tools(); tools != "" {
			state += " in " + tools
		}

		m.choices[i] = choice{
			label: label, state: state, mark: stateMarks[row.state], ticked: len(row.installed) > 0,
			note: strings.TrimSuffix(row.Repo+": "+truncate(row.Description, 72), ": "),
		}
	}

	// Two of one name would overwrite each other.
	m.refuse = func(i int) error {
		for j, other := range rows {
			if j != i && m.choices[j].ticked && other.Kind == rows[i].Kind &&
				strings.EqualFold(other.Name, rows[i].Name) {
				return errors.New("untick " + other.Label() + " first: both install to the same place")
			}
		}

		return nil
	}

	return m
}

func truncate(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}

	return string(runes[:n-1]) + "…"
}

// ---------------------------------------------------------------- tools

// takes is why the run's kind cannot be installed in d; nil when it can.
func (s *artifactRun) takes(d gateway.Detected) error {
	if !d.Found {
		return exit.New(exit.NotFound, d.Name+" ("+d.Binary+") is not on PATH")
	}

	if !registry.Supports(s.kind, d.ID) {
		return exit.New(exit.Blocked, d.Name+" takes no "+s.noun()+"s from hep; these do: "+
			strings.Join(registry.SupportedHarnesses(s.kind), ", "))
	}

	if s.kind == registry.KindSkill {
		return gateway.ReadsInstalledSkills(s.env.Source, d.ID)
	}

	return nil
}

// withHepos are the install targets that have something from hepos: models, the
// plugin, or an artifact.
func (s *artifactRun) withHepos(detected []gateway.Detected) (map[string]bool, error) {
	have := map[string]bool{}

	for _, product := range []string{gateway.ProductGateway, gateway.ProductPlugin, hepm.id} {
		installs, err := s.service.Installed(product, s.profile)
		if err != nil {
			return nil, err
		}

		for _, install := range installs {
			have[install.Target()] = true
		}
	}

	packages, err := s.registryPackages()
	if err != nil {
		return nil, err
	}

	for _, p := range packages {
		have[p.Harness] = true
	}

	home, err := s.env.Source.Home()
	if err != nil {
		return nil, err
	}

	for _, d := range detected {
		if plugin, ok := gateway.PluginFor(s.env.Source, home, s.profile, d); ok && plugin.Status().Installed {
			have[d.Target()] = true
		}
	}

	return have, nil
}

// targets are the found tools that take the run's kind, each omp profile apart,
// and what the others on PATH say instead.
func (s *artifactRun) targets(ctx context.Context) (targets []gateway.Detected, off []string, err error) {
	for _, d := range s.service.Detect(ctx) {
		if !d.Found || !registry.Supports(s.kind, d.ID) {
			continue
		}

		if refused := s.takes(d); refused != nil {
			off = append(off, refused.Error())

			continue
		}

		if d.ID != ompHarness {
			targets = append(targets, d)

			continue
		}

		profiles, _, err := s.ompProfiles(s.flags.ompProfiles)
		if err != nil {
			return nil, nil, err
		}

		for _, profile := range slices.Compact(slices.Sorted(slices.Values(profiles))) {
			targets = append(targets, d.WithProfile(profile))
		}
	}

	return targets, off, nil
}

// pickTools pairs entries with the tools to install them in: the --harness
// ones; else the ones the person picks, or without a terminal or with --yes the
// ones that have hepos.
func (s *artifactRun) pickTools(ctx context.Context, entries []registry.Entry) ([]artifactPick, error) {
	named, err := s.namedTools(ctx)
	if err != nil {
		return nil, err
	}

	if named != nil {
		return picksFor(entries, named), nil
	}

	targets, off, err := s.targets(ctx)
	if err != nil {
		return nil, err
	}

	if len(targets) == 0 {
		return nil, exit.New(exit.NotFound, strings.Join(append([]string{"no tool that takes " + s.noun() +
			"s from hep is on PATH (" + strings.Join(registry.SupportedHarnesses(s.kind), ", ") + ")"}, off...), "\n"))
	}

	have, err := s.withHepos(targets)
	if err != nil {
		return nil, err
	}

	with := slices.DeleteFunc(slices.Clone(targets), func(d gateway.Detected) bool { return !have[d.Target()] })

	if s.interactive() && !s.flags.yes {
		if targets, err = s.askTools(ctx, entries, targets, with, off); err != nil {
			return nil, err
		}

		return picksFor(entries, targets), nil
	}

	installed, err := s.receipts()
	if err != nil {
		return nil, err
	}

	if len(with) == 0 && !slices.ContainsFunc(entries, func(e registry.Entry) bool {
		return slices.ContainsFunc(installed, func(p gateway.Package) bool { return s.isEntry(p, e) })
	}) {
		return nil, exit.New(
			exit.NotFound,
			"no tool has hepos yet; run `hep install`, or name the tools with --harness",
		)
	}

	return picksFor(entries, with), nil
}

func picksFor(entries []registry.Entry, tools []gateway.Detected) []artifactPick {
	picks := make([]artifactPick, len(entries))
	for i, e := range entries {
		picks[i] = artifactPick{Entry: e, selected: tools}
	}

	return picks
}

// namedTools are the --harness tools, with omp's --omp-profile profiles, else
// the ones that have hepos, else the active one; nil without either flag.
func (s *artifactRun) namedTools(ctx context.Context) ([]gateway.Detected, error) {
	names, err := uninstallTargets(s.flags.harnesses, s.flags.ompProfiles)
	if err != nil || len(names) == 0 {
		return nil, err
	}

	detected := s.service.Detect(ctx)

	for _, name := range names {
		id, _ := gateway.ParseTarget(name)

		if err = s.takes(
			detected[slices.IndexFunc(detected, func(d gateway.Detected) bool { return d.ID == id })],
		); err != nil {
			return nil, err
		}
	}

	targets, _, err := s.targets(ctx)
	if err != nil {
		return nil, err
	}

	named := slices.DeleteFunc(targets, func(d gateway.Detected) bool {
		return !slices.ContainsFunc(names, func(name string) bool { return gateway.MatchesTarget(name, d.Target()) })
	})

	if len(s.flags.ompProfiles) > 0 {
		return named, nil
	}

	have, err := s.withHepos(named)
	if err != nil {
		return nil, err
	}

	inOMP := slices.ContainsFunc(named, func(d gateway.Detected) bool { return d.ID == ompHarness && have[d.Target()] })

	active, err := gateway.ActiveOMPProfile(s.env.Source)
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(named, func(d gateway.Detected) bool {
		return d.ID == ompHarness && (inOMP && !have[d.Target()] || !inOMP && d.Profile != active)
	}), nil
}

// askTools asks which of targets get entries; the ones with hepos start ticked.
// A tool that has every entry already is updated without a question, and one
// tool alone needs none.
func (s *artifactRun) askTools(
	ctx context.Context, entries []registry.Entry, targets, with []gateway.Detected, off []string,
) ([]gateway.Detected, error) {
	receipts, err := s.receipts()
	if err != nil {
		return nil, err
	}

	var already []string

	offer := slices.DeleteFunc(slices.Clone(targets), func(d gateway.Detected) bool {
		has := !slices.ContainsFunc(entries, func(e registry.Entry) bool {
			return !slices.ContainsFunc(receipts, func(p gateway.Package) bool {
				return p.Harness == d.Target() && s.isEntry(p, e)
			})
		})
		if has {
			already = append(already, s.label(d.Harness, d.Profile))
		}

		return has
	})

	if len(offer) == 0 || len(targets) == 1 {
		return offer, nil
	}

	what := fmt.Sprintf("%d %ss", len(entries), s.noun())
	if len(entries) == 1 {
		what = entries[0].Name
	}

	m := &multiSelect{
		title: "Add " + what + " to:", noun: "tool", footer: strings.Join(off, "\n"),
		choices: make([]choice, len(offer)), allowNone: len(already) > 0,
	}

	if len(already) > 0 {
		m.footer = strings.TrimSuffix("Already there, updated too: "+strings.Join(already, ", ")+"\n"+m.footer, "\n")
	}

	for i, d := range offer {
		m.choices[i] = choice{
			label: s.label(d.Harness, d.Profile),
			ticked: slices.ContainsFunc(with, func(w gateway.Detected) bool {
				return w.Target() == d.Target()
			}),
		}
	}

	picked, err := s.env.pick(ctx, s.errOut(), m)

	return pickedOf(offer, picked), err
}

// ---------------------------------------------------------------- changing

// artifactChange is what one run does.
type artifactChange struct {
	// remove matches the receipts to remove; nil for none.
	remove func(gateway.Package) bool
	picks  []artifactPick
}

// plan plans agnthub's configuration and what installs where, and refuses what
// hep cannot prove it owns. An entry of a kind and name the change first removes
// is checked once that is gone (removed).
func (s *artifactRun) plan(ctx context.Context, change artifactChange, removed bool) (
	*gateway.InstallPlan, []registryAction, error,
) {
	if len(change.picks) == 0 {
		return &gateway.InstallPlan{}, nil, nil
	}

	plan, err := s.planRegistryTools(ctx, s.box, s.flags.auth, s.flags.force)
	if err != nil {
		return nil, nil, err
	}

	actions, err := s.registryActions(change.picks)
	if err != nil {
		return nil, nil, err
	}

	packages, err := s.registryPackages()
	if err != nil {
		return nil, nil, err
	}

	checked := actions

	if change.remove != nil && !removed {
		checked = slices.DeleteFunc(slices.Clone(actions), func(a registryAction) bool {
			return slices.ContainsFunc(packages, func(p gateway.Package) bool {
				return change.remove(p) && p.Kind == a.Kind && strings.EqualFold(p.Name, a.Name)
			})
		})
	}

	return plan, actions, s.registryConflicts(checked)
}

// apply makes change: it says what will happen and who published it, asks once,
// removes, then installs. Without anything to do it changes nothing.
func (s *artifactRun) apply(ctx context.Context, change artifactChange) error {
	if !s.flags.dryRun {
		unlock, err := s.service.Lock()
		if err != nil {
			return err
		}

		defer unlock()

		if s.key != nil && !s.flags.keyStdin {
			if err = s.keyUnchanged(s.key, s.stored); err != nil {
				return err
			}
		}
	}

	plan, actions, err := s.plan(ctx, change, false)
	if err != nil {
		return err
	}

	var removals []registryRemoval

	if change.remove != nil {
		if _, removals, err = s.registryRemovals(change.remove); err != nil {
			return err
		}
	}

	var freed []string

	for _, removal := range removals {
		if !removal.agent() {
			continue
		}

		for _, receipt := range removal.Receipts {
			freed = append(freed, receipt.Path)
		}
	}

	for i := range actions {
		actions[i].freed = freed
	}

	// What an agent brings along is known before the question, and in a dry run:
	// only agnthub's own plan tells.
	if err = s.planRequired(ctx, actions); err != nil {
		return err
	}

	twice, err := s.inProject(actions)
	if err != nil {
		return err
	}

	asks := s.interactive() && !s.flags.yes
	if len(twice) > 0 && !asks && !s.flags.dryRun {
		return errTwice(twice)
	}

	pending := slices.ContainsFunc(actions, registryAction.pending)

	if pending || len(removals) > 0 {
		if err = s.announce(actions, removals); err != nil {
			return err
		}
	}

	for _, double := range twice {
		fmt.Fprintln(s.errOut(), "hep: "+double)
	}

	if s.flags.dryRun {
		return s.reportDryRun(plan, actions, change)
	}

	if !pending && !plan.Changed() && len(removals) == 0 {
		// An earlier hep left these apart.
		if err = s.joinRecorded(); err != nil {
			return err
		}

		return s.report(plan, actions, nil)
	}

	if asks {
		ok, err := s.confirm(ctx, "Continue?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	result, err := s.change(ctx, change, &plan, &actions)

	// What was done before a failure is reported beside it.
	if err != nil && !jsonOutput(s.cmd) && (result == nil || len(result.removed) == 0) &&
		!slices.ContainsFunc(actions, func(a registryAction) bool { return a.done }) {
		return err
	}

	return errors.Join(err, s.report(plan, actions, result))
}

// change removes, then installs, into plan and actions.
func (s *artifactRun) change(
	ctx context.Context, change artifactChange, plan **gateway.InstallPlan, actions *[]registryAction,
) (result *registryUninstall, err error) {
	if s.key != nil && !s.stored {
		if _, err = s.saveKey(s.key); err != nil {
			return nil, err
		}
	}

	var tools registry.Tools

	if len(change.picks) > 0 {
		if tools, err = s.box.Ensure(ctx, slices.ContainsFunc(*actions, func(a registryAction) bool {
			return !a.Current && a.Kind == registry.KindAgent
		}), true); err != nil {
			return nil, err
		}
	}

	if change.remove != nil {
		if result, err = s.removeReceipts(ctx, change.remove, s.flags.force); err != nil {
			return nil, err
		}

		if err = result.left(); err != nil || len(change.picks) == 0 {
			return result, err
		}

		// Removing the last one also restores agnthub's configuration.
		if *plan, *actions, err = s.plan(ctx, change, true); err != nil {
			return result, err
		}

		if err = s.planRequired(ctx, *actions); err != nil {
			return result, err
		}
	}

	if err = s.service.Apply(*plan); err != nil {
		return result, err
	}

	s.printKept((*plan).Plans)

	return result, s.runInstallActions(ctx, tools, s.client.Credential, *actions)
}

// announce says on stderr what the run will do and, for each version it
// installs, who published it and what the Registry noticed.
func (s *artifactRun) announce(actions []registryAction, removals []registryRemoval) error {
	w := s.errOut()

	for _, removal := range removals {
		fmt.Fprintf(w, "- %s %s out of %s\n", artifactNoun(removal.Kind), removal.Name,
			strings.Join(harnessNames(receiptHarnesses(removal.Receipts)), ", "))
	}

	for _, a := range actions {
		if !a.pending() {
			continue
		}

		fmt.Fprintf(w, "%s %s %s (%s) for %s\n", s.mark(a.state()), artifactNoun(a.Kind), a.Name, shortCommit(a.Commit),
			strings.Join(harnessNames(a.Harnesses), ", "))

		if a.Current {
			continue
		}

		if err := showIdentity(indented{w}, a.Identity, a.Advice, a.Repo, a.Kind, a.Name); err != nil {
			return err
		}

		if err := s.announceRequired(a); err != nil {
			return err
		}
	}

	s.printSharedSkills(actions)
	s.printElsewhere(actions)

	return s.printStrangers(actions)
}

// indented writes each line under the one before it.
type indented struct{ io.Writer }

func (w indented) Write(text []byte) (int, error) {
	_, err := io.WriteString(
		w.Writer,
		"    "+strings.ReplaceAll(strings.TrimSuffix(string(text), "\n"), "\n", "\n    ")+"\n",
	)

	return len(text), err
}

// printStrangers names a skill's copies in the own directories of the tools it
// goes to that did not come from hep: the tool would find both.
func (s *artifactRun) printStrangers(actions []registryAction) error {
	packages, err := s.registryPackages()
	if err != nil {
		return err
	}

	for _, a := range actions {
		if a.Kind != registry.KindSkill || !a.pending() {
			continue
		}

		var seen []string

		for _, harness := range a.Harnesses {
			for _, path := range s.strangers(a, harness, packages) {
				if !slices.Contains(seen, path) {
					seen = append(seen, path)
					fmt.Fprintln(s.errOut(), "hep: "+s.alsoThere(a.Name, path))
				}
			}
		}
	}

	return nil
}

// state is what the run finds of the action's artifact.
func (a registryAction) state() string {
	switch {
	case !a.pending():
		return stateCurrent
	case a.outdated || a.Current:
		return stateUpdate
	default:
		return stateNew
	}
}

// ---------------------------------------------------------------- reporting

type artifactReport struct {
	Env     string                `json:"env"`
	Kind    string                `json:"kind"`
	Entries []registryEntryReport `json:"entries"`
	// Removal is what a remove took out, or would.
	Removal *registryUninstallReport `json:"removal,omitempty"`
	// Config is agnthub's configuration, whose skill installer hep sets.
	Config *harnessReport `json:"config,omitempty"`
	DryRun bool           `json:"dry_run"`
}

func (s *artifactRun) document(plan *gateway.InstallPlan, actions []registryAction) artifactReport {
	report := artifactReport{
		Env:     s.profile.Name,
		Kind:    s.kind,
		DryRun:  s.flags.dryRun,
		Entries: make([]registryEntryReport, 0, len(actions)),
	}

	if plan != nil {
		for _, harness := range plan.Plans {
			report.Config = &harnessReport{
				ID: harness.ID, Name: harness.Name, Files: harness.Files, Changed: len(harness.Changes) > 0,
				Kept: harness.Kept,
			}
		}
	}

	tools := s.box.Paths()

	for _, a := range actions {
		entry := registryEntryReport{
			Kind:      a.Kind,
			Name:      a.Name,
			Source:    a.Source,
			Commit:    a.Commit,
			Harnesses: a.Harnesses,
			State:     a.state(),
			Changed: a.done ||
				s.flags.dryRun && a.pending(),
			Identity: a.Identity,
			Advice:   a.Advice,
			Requires: a.requires,
		}

		if a.err != nil {
			entry.Error = a.err.Error()
		}

		if !a.Current {
			for i, run := range a.runs() {
				entry.Commands = append(entry.Commands, append([]string{a.tool(tools)}, a.args(i, run)...))
			}
		}

		report.Entries = append(report.Entries, entry)
	}

	return report
}

// report prints what the run did; result is nil when nothing was to be removed.
func (s *artifactRun) report(plan *gateway.InstallPlan, actions []registryAction, result *registryUninstall) error {
	if jsonOutput(s.cmd) {
		document := s.document(plan, actions)
		if result != nil {
			document.Removal = result.report()
		}

		return printJSON(s.cmd, document)
	}

	w := s.out()

	if result != nil {
		s.printRegistryUninstall(result)
	}

	if len(actions) == 0 && result == nil {
		fmt.Fprintln(w, "hep installed no "+s.noun()+"s for --env "+s.profile.Name+" that it can update.")
	}

	done := false

	for _, a := range actions {
		where := strings.Join(harnessNames(a.Harnesses), ", ")
		icon, says := s.mark(a.state()), "already up to date in "+where

		switch {
		case a.err != nil:
			icon, says = failedMark.in(style.UTF8(s.env.Source)), "failed"
		case !a.pending():
		case !a.done:
			icon, says = failedMark.in(style.UTF8(s.env.Source)), "not installed: the one before it failed"
		case a.state() == stateUpdate:
			done, says = true, "updated in "+where
		default:
			done, says = true, "installed in "+where
		}

		fmt.Fprintf(w, "%s %s (%s): %s\n", icon, a.Name, shortCommit(a.Commit), says)
	}

	if done {
		fmt.Fprintln(w, "Start a new session in each tool to use them.")
	}

	return nil
}

// reportDryRun prints what the run would change and the commands it would run.
func (s *artifactRun) reportDryRun(plan *gateway.InstallPlan, actions []registryAction, change artifactChange) error {
	var (
		config []*gateway.Change
		lines  []string
		err    error
	)

	if change.remove != nil {
		if config, lines, err = s.dryRemoval(change.remove, s.flags.force); err != nil {
			return err
		}
	}

	document := s.document(plan, actions)

	if jsonOutput(s.cmd) {
		if change.remove != nil {
			document.Removal = &registryUninstallReport{Actions: lines, Restored: len(config) > 0}
		}

		return printJSON(s.cmd, document)
	}

	for _, harness := range plan.Plans {
		config = append(config, harness.Changes...)
	}

	for i, entry := range document.Entries {
		for _, command := range entry.Commands {
			lines = append(lines, "would run: "+strings.Join(command, " "))
		}

		for _, double := range actions[i].doubles {
			lines = append(lines, "would remove: "+double.Path)
		}
	}

	w := s.out()

	for _, c := range config {
		fmt.Fprint(w, gateway.Diff(c))
	}

	for _, line := range lines {
		fmt.Fprintln(w, line)
	}

	if len(config) == 0 && len(lines) == 0 {
		fmt.Fprintln(w, "Nothing to change.")
	}

	return nil
}
