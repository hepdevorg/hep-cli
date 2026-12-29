package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/mod/semver"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/style"
)

// States of a tool, by what a run of `hep install` would change in it.
const (
	// stateNew: neither hep's models nor the hepos plugin are there.
	stateNew     = "new"
	stateUpdate  = "update"
	stateCurrent = "up_to_date"
)

// mark is an icon and what stands for it where UTF-8 does not show.
type mark struct{ icon, ascii string }

var (
	stateMarks = map[string]mark{stateNew: {"+", "+"}, stateUpdate: {"↑", "^"}, stateCurrent: {"✓", "="}}
	failedMark = mark{"✗", "x"}
	keptMark   = mark{"!", "!"}
)

func (m mark) in(utf8 bool) string {
	if utf8 {
		return m.icon
	}

	return m.ascii
}

// tool is one coding tool (one omp profile) and what this run does to it.
type tool struct {
	// models is hep's record of the models it wrote; nil for none.
	models *gateway.Install
	// plugin is how the tool installs the hepos plugin; nil when this run
	// leaves plugins alone.
	plugin *gateway.Plugin
	// plan is the models hep would write; nil for a tool with its own.
	plan *gateway.InstallPlan
	// stdio is the removal of the hepm server hep added before the plugin
	// brought it; nil for none.
	stdio *gateway.UninstallPlan
	// former is the removal of the models an earlier build of hep wrote in a tool
	// that gets none (Harness.ModelsLater).
	former *gateway.UninstallPlan
	// formerStays: the person changed those models, so they stay.
	formerStays bool
	// edits are the changes to the tool's files hep makes itself to install
	// the plugin.
	edits []*gateway.Change
	// skills are hepos's own skills hep installed there before the plugin
	// brought them.
	skills []gateway.Package
	// err is why the tool cannot be set up, or what failed.
	err error
	// auth, scope and makeDefault are the flags' where given, else what the
	// tool has from an earlier run, else the defaults.
	auth, scope string
	state       string
	kept        []gateway.KeptBackup
	gateway.Detected
	had gateway.PluginStatus
	// edited: the person changed what hep wrote.
	edited bool
	// taken: another environment is set up there, and the tool takes one.
	taken bool
	// changed is whether this run changed anything, pluginChanged the plugin.
	changed, pluginChanged bool
	makeDefault            bool
}

// setup is one `hep install`.
type setup struct {
	*gatewayRun
	// session is hep's sign-in when the run started; nil for none.
	session *gateway.Session
	// unlisted is why the models could not be listed.
	unlisted error
	// key and keyModels are key mode's key and what it lists, models what
	// hep's sign-in lists.
	key       []byte
	keyModels modelLists
	models    modelLists
	catalog   gateway.CodexCatalog
	flags     installFlags
	// newest and checked are what lookUpPlugin found.
	newest    string
	checked   bool
	lookedUp  bool
	keyStored bool
	// keyFreed: this run took out models that used the stored key.
	keyFreed  bool
	device    bool
	noKeyring bool
	// cacheHour: the person agreed to Claude Code's one-hour prompt cache.
	cacheHour bool
}

// record is hep's install of product in target; nil for none.
func (r *gatewayRun) record(product, target string) (*gateway.Install, error) {
	installs, err := r.service.Installed(product, r.profile)
	if err != nil {
		return nil, err
	}

	for _, install := range installs {
		if install.Target() == target {
			return install, nil
		}
	}

	return nil, nil
}

// tool reads what d has from hepos.
func (s *setup) tool(ctx context.Context, d gateway.Detected) (*tool, error) {
	t := &tool{Detected: d}

	var err error
	if t.models, err = s.record(gateway.ProductGateway, d.Target()); err != nil {
		return nil, err
	}

	t.err = s.keepChoices(t)

	// A project's Claude Code settings hold the models alone.
	if s.flags.noPlugin || d.ID == claudeCode && t.scope == gateway.ScopeProject {
		return t, nil
	}

	home, err := s.service.Source.Home()
	if err != nil {
		return nil, err
	}

	plugin, ok := gateway.PluginFor(s.service.Source, home, s.profile, d)
	if !ok {
		return nil, exit.New(exit.Blocked, elsewhere(d.Harness))
	}

	t.plugin, t.had = plugin, plugin.Status()

	// A file of one tool that hep cannot read stops that tool alone.
	if err = s.planFormer(t); err != nil && t.err == nil {
		t.err = err
	}

	if t.had.Known && !t.had.Own && !t.had.Leave {
		s.lookUpPlugin(ctx)
		plugin.Want(s.newest, s.checked)
		t.had = plugin.Status()
	}

	if t.had.Known {
		if t.edits, err = plugin.InstallChanges(); err != nil {
			return nil, err
		}
	}

	if t.skills, err = s.ownSkillsOf(d.Target()); err != nil {
		return nil, err
	}

	stdio, err := s.record(hepm.id, d.Target())
	if err != nil || stdio == nil {
		return t, err
	}

	t.stdio, err = s.service.PlanUninstall(hepm.id, s.profile, []string{d.Target()}, s.flags.force)
	// One the person changed stays, and finish says so.
	if err != nil && exit.CodeOf(err) != exit.Conflict && t.err == nil {
		t.err = err
	}

	return t, nil
}

// planFormer plans the removal of t.former, or notes that the person changed it.
func (s *setup) planFormer(t *tool) error {
	if !t.ModelsLater || t.models == nil {
		return nil
	}

	plan, err := s.service.PlanUninstall(gateway.ProductGateway, s.profile, []string{t.Target()}, s.flags.force)
	if exit.CodeOf(err) == exit.Conflict {
		t.formerStays = true

		return nil
	}

	if err != nil {
		return err
	}

	t.former = plan

	return nil
}

// formerKept says that the models the person changed stay.
func (s *setup) formerKept(t *tool) string {
	return "you changed the hepos models in " + s.label(t.Harness, t.Profile) + ", so hep left them; " +
		modelsLater(t.Harness)
}

// lookUpPlugin looks up the hepos plugin's newest release, once a run, and says
// when hep has to go without it or without one that it needs.
func (s *setup) lookUpPlugin(ctx context.Context) {
	if s.lookedUp {
		return
	}

	s.lookedUp = true
	s.newest, s.checked = latestPlugin(ctx, s.env)
	needs := strings.TrimPrefix(gateway.MinPlugin, "v")

	switch {
	case ctx.Err() != nil:
	case !s.checked && s.newest != "":
		fmt.Fprintf(s.errOut(), "hep: could not look up the newest hepos plugin; the newest hep knows of is %s\n",
			strings.TrimPrefix(s.newest, "v"))
	case !s.checked:
		fmt.Fprintf(s.errOut(), "hep: could not look up the newest hepos plugin; this hep needs %s or later\n", needs)
	case semver.Compare(s.newest, gateway.MinPlugin) < 0:
		fmt.Fprintf(
			s.errOut(),
			"hep: the hepos plugin %s this hep needs is not published yet; run `hep install` again "+
				"once it is\n",
			needs,
		)
	}
}

// keepChoices sets how hep sets the tool up: a run without a flag keeps what an
// earlier one chose, so running it again repairs and never switches.
func (s *setup) keepChoices(t *tool) error {
	t.auth, t.scope, t.makeDefault = s.flags.authOf(t.models), s.flags.scope, s.flags.makeDefault

	if t.scope == "" {
		t.scope = gateway.ScopeUser
	}

	switch {
	case t.models == nil:
	case t.ID == claudeCode && s.flags.scope == "":
		// A project install's settings are in its project, wherever this runs.
		if root, ok := gateway.ClaudeProjectRoot(t.models); ok {
			t.scope, s.service.Cwd = gateway.ScopeProject, root

			return s.service.CheckProjectScope()
		}
	case t.ID == codex && !s.flags.defaultGiven:
		state, err := gateway.InspectCodex(t.models, s.profile)
		t.makeDefault = state.MadeDefault

		return err
	}

	return nil
}

// targets are d, or its omp profiles: the --omp-profile ones, every one in
// the list, else those with hepos, or the active one when none has it.
func (s *setup) targets(ctx context.Context, d gateway.Detected) ([]gateway.Detected, error) {
	if d.ID != ompHarness {
		return []gateway.Detected{d}, nil
	}

	profiles, active, err := s.ompProfiles(s.flags.ompProfiles)
	if err != nil {
		return nil, err
	}

	all := make([]gateway.Detected, len(profiles))
	for i, profile := range profiles {
		all[i] = d.WithProfile(profile)
	}

	if len(s.flags.ompProfiles) > 0 || len(s.flags.harnesses) == 0 && !s.flags.yes {
		return all, nil
	}

	var have []gateway.Detected

	for _, d := range all {
		t, err := s.tool(ctx, d)
		if err != nil {
			return nil, err
		}

		if t.models != nil || t.had.Installed {
			have = append(have, d)
		}
	}

	if len(have) == 0 {
		return []gateway.Detected{d.WithProfile(active)}, nil
	}

	return have, nil
}

// ---------------------------------------------------------------- planning

// prepare reads what the plans need and plans every tool, changing nothing.
// With a new key it adds OpenCode when its key file still holds another.
func (s *setup) prepare(ctx context.Context, tools []*tool) ([]*tool, error) {
	keyed := slices.DeleteFunc(slices.Clone(tools), func(t *tool) bool { return !t.uses(gateway.AuthKey) })
	login := slices.DeleteFunc(slices.Clone(tools), func(t *tool) bool { return !t.uses(gateway.AuthLogin) })

	var err error

	switch {
	case len(keyed) > 0 && (s.flags.auth == gateway.AuthKey || s.flags.keyStdin):
		if tools, err = s.prepareKey(ctx, tools); err != nil {
			return nil, err
		}
	case s.flags.auth == "" && s.flags.keyStdin:
		return nil, exit.New(exit.Usage, "--key-stdin replaces the key of tools that use one, and none here does; "+
			"add --auth key to give them one")
	case len(keyed) > 0:
		s.keepKey(ctx, keyed)
	}

	if len(login) > 0 {
		if err = s.prepareLogin(ctx, login); err != nil {
			return nil, err
		}
	}

	for _, t := range tools {
		if t.err == nil && t.Plan != nil {
			t.plan, t.err = s.planModels(ctx, t, false)

			other, claimed := errors.AsType[*gateway.ClaimedError](t.err)
			if t.taken = claimed && t.ID == claudeCode; t.taken {
				t.err = exit.New(exit.Conflict, "it is set up for --env "+other.Env+" and takes one environment at a "+
					"time; to switch, run `hep uninstall --harness "+t.ID+" --env "+other.Env+"`, then `"+
					s.setUpCommand(t.ID, t.Profile)+"`")
			}
		}

		t.judge()
	}

	return tools, nil
}

// uses reports whether hep sets the tool's models up with auth.
func (t *tool) uses(auth string) bool { return t.err == nil && t.Plan != nil && t.auth == auth }

// toolIDs are the harness IDs of tools, each once.
func toolIDs(tools []*tool) []string {
	ids := make([]string, 0, len(tools))
	for _, t := range tools {
		if !slices.Contains(ids, t.ID) {
			ids = append(ids, t.ID)
		}
	}

	return ids
}

// modelsOf is what the gateway lists for t with the credential it uses.
func (s *setup) modelsOf(t *tool) []gateway.Model {
	if t.auth == gateway.AuthKey {
		return s.keyModels.of(t.ID)
	}

	return s.models.of(t.ID)
}

// keepKey reads what tools that keep their key need. Without a usable key they
// fail, and the other tools go on.
func (s *setup) keepKey(ctx context.Context, keyed []*tool) {
	ids := toolIDs(keyed)

	s.gatewayRun.key.remedy = keyRemedy(s.profile, strings.Join(ids, ","))

	var err error
	if s.key, err = s.usableKey(); err == nil {
		s.keyStored = true
		s.keyModels, err = s.listModels(ctx, s.key, ids...)
	}

	if err == nil {
		return
	}

	for _, t := range keyed {
		t.err = err
		if exit.CodeOf(err) == exit.Auth {
			t.err = exit.With(exit.Auth, fmt.Errorf("%w, or sign in instead: `%s --auth login`", err,
				s.setUpCommand(t.ID, t.Profile)))
		}
	}
}

// prepareKey reads what key mode needs with a key given now.
func (s *setup) prepareKey(ctx context.Context, tools []*tool) (_ []*tool, err error) {
	s.gatewayRun.key.remedy = "pipe it with --key-stdin"

	if s.key, s.keyStored, err = s.gatewayKey(s.flags.keyStdin); err != nil {
		return nil, err
	}

	if tools, err = s.staleOpenCode(ctx, tools); err != nil {
		return nil, err
	}

	if s.keyModels, err = s.listModels(ctx, s.key, toolIDs(tools)...); err != nil {
		return nil, err
	}

	for _, t := range tools {
		if t.ID == openCode && !s.flags.openCodeAllowed() {
			t.err = errOpenCodeOptIn
		}
	}

	return tools, nil
}

// staleOpenCode adds OpenCode when it is set up and its key file lacks the
// key: a new one, or one an earlier run stored but failed to write there.
func (s *setup) staleOpenCode(ctx context.Context, tools []*tool) ([]*tool, error) {
	if slices.ContainsFunc(tools, func(t *tool) bool { return t.ID == openCode }) {
		return tools, nil
	}

	install, err := s.record(gateway.ProductGateway, openCode)
	if err != nil || install == nil || install.Auth != gateway.AuthKey ||
		!gateway.OpenCodeKeyStale(install, s.credentialsDir(), s.profile, s.key) {
		return tools, err
	}

	detected := s.service.Detect(ctx)
	d := detected[slices.IndexFunc(detected, func(d gateway.Detected) bool { return d.ID == openCode })]

	if !d.Supports(gateway.AuthKey) {
		return tools, nil
	}

	if !s.flags.openCodeKeyFile {
		return nil, exit.New(
			exit.Usage,
			"OpenCode's key file needs the new key; re-run with --auth key --opencode-key-file "+
				"or uninstall OpenCode (hep uninstall --harness opencode --env "+s.profile.Name+")",
		)
	}

	t, err := s.tool(ctx, d)

	return append(tools, t), err
}

func (s *setup) prepareLogin(ctx context.Context, tools []*tool) (err error) {
	if s.session, err = s.currentSession(); err != nil {
		return err
	}

	native := func(t *tool) bool {
		return t.ID == codex && gateway.LoginSignIn(t.ID, t.Version) == gateway.SignInHarness
	}

	s.noKeyring = slices.ContainsFunc(tools, native) && !s.service.Store.KeyringAvailable()
	s.unlisted = errNotListed

	if s.session != nil {
		s.listForTools(ctx, tools)
	}

	for _, t := range tools {
		if t.ID != codex {
			continue
		}

		// Codex keeps its own sign-in in the OS keyring, or (0.167 and
		// later) a file.
		if s.noKeyring && !gateway.CodexCanStoreInFile(t.Version) {
			t.err = exit.New(exit.Blocked, "Codex "+t.Version.String()+" keeps its hepos sign-in only in the OS "+
				"credential store, which is unavailable; upgrade Codex to 0.167 or later, or use --auth key")

			continue
		}

		s.catalog, s.device = s.checkCodex(ctx, t.Detected, s.session != nil)
	}

	return nil
}

// errNotListed: the models were not asked for, without a sign-in or a tool
// that needs hep to write them.
var errNotListed = errors.New("hep is not signed in")

// listForTools lists the models hep writes for tools (modelHarness) with hep's
// sign-in.
func (s *setup) listForTools(ctx context.Context, tools []*tool) {
	var written []*tool

	for _, t := range tools {
		if t.listed() {
			written = append(written, t)
		}
	}

	if len(written) > 0 {
		s.models, s.unlisted = s.listLoginModels(ctx, toolIDs(written)...)
	}
}

// takesModels: hep writes the tool's models, because it does not list the
// Gateway's itself.
func (t *tool) takesModels() bool { return gateway.ModelValue(t.ID) != nil }

// listed: hep writes the tool's models from its own sign-in's listing.
func (t *tool) listed() bool { return t.auth == gateway.AuthLogin && t.takesModels() }

func (s *setup) planModels(ctx context.Context, t *tool, keepMarketplace bool) (*gateway.InstallPlan, error) {
	var key []byte
	if t.auth == gateway.AuthKey {
		key = s.key
	}

	return s.service.PlanInstall(ctx, gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: s.profile, Auth: t.auth, Scope: t.scope,
		Harnesses: []gateway.Detected{t.Detected}, Models: s.modelsOf(t), Key: key,
		ModelsUnlisted: t.auth == gateway.AuthLogin && s.unlisted != nil,
		MakeDefault:    t.makeDefault, Force: s.flags.force, CodexFileStore: s.noKeyring,
		CodexCatalog: s.catalog, CodexDevice: s.device, ClaudeCacheHour: s.cacheHour,
		NoPlugin: s.flags.noPlugin, KeepClaudeMarketplace: keepMarketplace,
	})
}

// judge sets the tool's state from what a run would change, never from the hep
// version that wrote it.
func (t *tool) judge() {
	t.edited = t.models != nil && len(gateway.Drift(t.models)) > 0 &&
		(t.err != nil || t.plan != nil && t.plan.Request.Force)

	switch {
	case t.models == nil && (t.plugin == nil || t.had.Known && !t.had.Installed):
		t.state = stateNew
	case t.err != nil || t.pending():
		t.state = stateUpdate
	default:
		t.state = stateCurrent
	}
}

// needsPlugin: the plugin is missing, outdated or from the former repository.
func (t *tool) needsPlugin() bool {
	return t.plugin != nil && !t.had.Leave && (!t.had.Installed || !t.had.Current)
}

// keeps says that the plugin stays as the person set it; "" when hep sets it up.
func (t *tool) keeps() string {
	switch {
	case t.plugin == nil:
		return ""
	case t.had.Leave && !t.had.Installed:
		return ownMarketplace(t.plugin.ID())
	case t.had.Pin != "":
		return "its hepos plugin stays at " + shorten(t.had.Pin) + ", as you set it"
	case t.had.Own:
		return "its hepos plugin stays, from a source of your own"
	}

	return ""
}

// ownMarketplace says how to add the plugin to Claude Code from the person's own
// marketplace.
func ownMarketplace(plugin string) string {
	return "its hepos marketplace is your own and stays; to add the plugin from it, run `claude plugin install " +
		plugin + "`"
}

// replaces is what installing the plugin replaces that the person may miss; ""
// for nothing.
func (t *tool) replaces() string {
	if !t.needsPlugin() {
		return ""
	}

	return t.had.Replaces
}

// leavePlugin has this run set up the tool's models alone, or take them out.
func (t *tool) leavePlugin() {
	t.plugin, t.stdio, t.skills, t.edits = nil, nil, nil, nil
	t.judge()
}

// pending is whether setting the tool up changes anything.
func (t *tool) pending() bool {
	return t.err == nil && (t.plan != nil && t.plan.Changed() || t.needsPlugin() || t.stdio != nil ||
		t.former != nil || len(t.skills) > 0)
}

// word is the tool's state in the list.
func (t *tool) word() string {
	switch {
	case t.edited:
		return "changed by you"
	case t.err != nil:
		return "cannot be set up"
	case t.state == stateCurrent && t.had.Pin != "":
		return "stays at " + shorten(t.had.Pin)
	case t.state == stateCurrent:
		return "up to date" + t.noModelsYet()
	}

	return t.state + t.noModelsYet()
}

// printWarnings says what the plans leave for the person to know.
func (s *setup) printWarnings(tools []*tool) {
	warn := s.env.warnOnce(s.errOut())

	for _, t := range tools {
		if t.plan == nil {
			continue
		}

		for _, warning := range t.plan.Warnings {
			warn(warning)
		}

		for _, note := range t.plan.Notes {
			fmt.Fprintln(s.errOut(), "hep: "+note)
		}

		if t.listed() && s.session != nil && s.unlisted != nil {
			fmt.Fprintf(s.errOut(), "hep: warning: %s's models were left as they were: %s; once signed in, "+
				"run `%s`\n", t.Name, s.unlisted, s.refreshCommand(t.ID))
		}

		// When Codex starts to keep it there; `hep status` says it from then on.
		if t.ID == codex && s.noKeyring && !s.codexInFile(t.models) {
			fmt.Fprintln(s.errOut(), "hep: the OS credential store is unavailable; Codex keeps its hepos sign-in in "+
				codexSignInFile)
		}
	}
}

// offersCacheHour reports whether to offer Claude Code's one-hour prompt cache:
// the person's own Claude plan pays for it, and nothing chooses a lifetime yet.
func (s *setup) offersCacheHour(tools []*tool) (bool, error) {
	i := slices.IndexFunc(tools, func(t *tool) bool { return t.ID == claudeCode && t.err == nil && t.plan != nil })
	if i < 0 || tools[i].scope == gateway.ScopeProject {
		return false, nil
	}

	if !gateway.ClaudePlanPays(s.modelsOf(tools[i])) {
		return false, nil
	}

	return s.service.ClaudeCacheUnset()
}

// noteCacheHour says how to get the one-hour cache: only a person's yes in a
// terminal changes what their plan is used for.
func (s *setup) noteCacheHour(offered bool) {
	if offered {
		fmt.Fprintf(
			s.errOut(),
			"hep: Claude Code can keep your conversation cached for an hour, so pauses use less of "+
				"your Claude plan; to choose that, run `hep install --env %s` in a terminal\n",
			s.profile.Name,
		)
	}
}

// codexInFile reports whether Codex, as install set it up, already keeps its
// sign-in in a file.
func (s *setup) codexInFile(install *gateway.Install) bool {
	if install == nil || install.Auth != gateway.AuthLogin {
		return false
	}

	state, err := gateway.InspectCodex(install, s.profile)

	return err == nil && state.FileStore
}

// ---------------------------------------------------------------- setting up

// signInFor signs hep in, in a terminal, when a tool uses hep's sign-in. It
// does so outside the lock: a person approving the device code must not hold up
// other hep commands. A sign-in made just now lists the models again.
func (s *setup) signInFor(ctx context.Context, tools []*tool) (signedIn bool, err error) {
	uses := func(t *tool) bool {
		return t.uses(gateway.AuthLogin) && t.RunsHep(gateway.AuthLogin)
	}
	if !slices.ContainsFunc(tools, uses) {
		return true, nil
	}

	if signedIn, err = s.ensureSignedIn(ctx, gateway.AudienceGateway); err != nil {
		if ctx.Err() != nil {
			return false, err
		}

		for _, t := range tools {
			if uses(t) {
				t.err = err
			}
		}

		return false, nil
	}

	if !signedIn || s.unlisted == nil {
		return signedIn, nil
	}

	after, err := s.currentSession()
	if err != nil {
		return signedIn, err
	}

	// The same sign-in would fail the same way.
	if after == nil || s.session != nil && after.ID == s.session.ID {
		return signedIn, nil
	}

	s.session = after
	s.listForTools(ctx, tools)

	for _, t := range tools {
		if t.listed() && s.unlisted != nil {
			fmt.Fprintf(s.errOut(), "hep: warning: %s's models were left as they were: %s; run `%s` later\n", t.Name,
				s.unlisted, s.refreshCommand(t.ID))
		}

		if t.ID == codex && t.auth == gateway.AuthLogin {
			s.catalog = s.codexCatalog(ctx, t.Version)
		}
	}

	return signedIn, nil
}

// setUp changes one tool: its models, the plugin, then what the plugin
// replaces and, once a person agreed, Claude Code's Brain rules.
func (s *setup) setUp(ctx context.Context, t *tool, rules bool) error {
	if t.plan != nil {
		if err := s.setUpModels(ctx, t); err != nil {
			return err
		}
	}

	if t.ModelsLater {
		if err := s.dropFormer(t); err != nil {
			return err
		}
	}

	if t.plugin == nil {
		return nil
	}

	pluginErr := s.setUpPlugin(ctx, t)

	return errors.Join(pluginErr, s.finish(ctx, t, rules && t.ID == claudeCode))
}

func (s *setup) setUpModels(ctx context.Context, t *tool) error {
	var registered claudeRegistration

	if t.ID == claudeCode && t.plugin != nil {
		var err error

		// Claude Code's own commands change its settings, before hep plans
		// them under the lock.
		registered, err = s.registerClaudePlugin(ctx, t)
		if err != nil {
			return err
		}

		t.pluginChanged = registered.ran && (registered.failed == nil || t.gotPlugin())
		t.changed = t.changed || registered.ran
	}

	unlock, err := s.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	if err = s.recordClaudePlugin(t.Detected, registered); err != nil {
		return err
	}

	if t.auth == gateway.AuthKey && (s.keyStored || !s.flags.keyStdin) {
		if err = s.keyUnchanged(s.key, s.keyStored); err != nil {
			return err
		}
	}

	// Plan again under the lock: the files may have changed meanwhile.
	if t.plan, err = s.planModels(ctx, t, registered.kept); err != nil {
		return err
	}

	if t.auth == gateway.AuthKey && !s.keyStored {
		if _, err = s.saveKey(s.key); err != nil {
			return err
		}

		s.keyStored = true
	}

	if err = s.service.Apply(t.plan); err != nil {
		return err
	}

	t.changed = t.changed || t.plan.Changed()
	s.keep(t, t.plan.Plans)

	return registered.failed
}

// keep records the backups an applied plan left in place.
func (s *setup) keep(t *tool, plans []gateway.HarnessPlan) {
	for _, plan := range plans {
		t.kept = append(t.kept, plan.Kept...)
	}

	// In an install only a backup that changed is news; --json names them all.
	for i := range plans {
		plans[i].Kept = slices.DeleteFunc(slices.Clone(plans[i].Kept), func(k gateway.KeptBackup) bool {
			return !k.Changed
		})
	}

	s.printKept(plans)
}

// setUpPlugin installs the hepos plugin with the tool's own commands, or moves
// it from its former repository. Claude Code's came with its settings.
func (s *setup) setUpPlugin(ctx context.Context, t *tool) error {
	if t.ID == claudeCode || !t.needsPlugin() {
		return nil
	}

	if t.had.Outdated {
		changed, err := s.updatePlugin(ctx, t)
		t.changed, t.pluginChanged = t.changed || changed, t.pluginChanged || changed

		return err
	}

	fmt.Fprintf(s.errOut(), "hep: installing the hepos plugin in %s…\n", s.label(t.Harness, t.Profile))

	if err := t.plugin.Install(ctx, s.runPlugin(ctx)); err != nil {
		what := "the hepos plugin was not installed"

		// A command can do its work and fail afterwards.
		if t.gotPlugin() {
			t.changed, t.pluginChanged = true, true
			what = "the hepos plugin is there, but its installation failed"
		} else if gateway.PluginNotOut(err) {
			return exit.New(exit.Blocked, "hepos's plugin for "+t.Name+" is not out yet")
		}

		return exit.With(exit.CodeOf(err), fmt.Errorf("%s: %w; run `%s` again", what, err,
			s.setUpCommand(t.ID, t.Profile)))
	}

	t.changed, t.pluginChanged = true, true

	return nil
}

// updatePlugin updates an outdated plugin with the tool's own commands, which the
// error names for the person to run. changed is whether it is another one now.
func (r *gatewayRun) updatePlugin(ctx context.Context, t *tool) (changed bool, err error) {
	fmt.Fprintf(r.errOut(), "hep: updating the hepos plugin in %s…\n", r.label(t.Harness, t.Profile))

	byHand, had := t.plugin.ByHand(), t.plugin.Status().Version

	if err = t.plugin.Install(ctx, r.runPlugin(ctx)); err != nil {
		err = exit.With(exit.CodeOf(err), fmt.Errorf("the hepos plugin was not updated: %w; to update it yourself, "+
			"run `%s`", err, byHand))
	}

	return t.plugin.Status().Version != had, err
}

// gotPlugin: the plugin is there now, and was not before this run.
func (t *tool) gotPlugin() bool {
	return t.had.Known && !t.had.Installed && t.plugin.Status().Installed
}

// setUpCommand sets up one tool.
func (r *gatewayRun) setUpCommand(id, profile string) string {
	return "hep install " + gateway.TargetArgs(id, profile) + " --env " + r.profile.Name
}

// runPlugin runs a tool's own commands.
func (r *gatewayRun) runPlugin(ctx context.Context) func(gateway.PluginCommand) error {
	return func(command gateway.PluginCommand) error {
		path, found := gateway.LookPath(r.service.Source, command.Args[0])
		if !found {
			return exit.New(exit.NotFound, command.Args[0]+" is not on PATH")
		}

		args := command.Args[1:]

		if len(command.Env) > 0 {
			args = slices.Concat(envArgs(command.Env), []string{path}, args)
			path = "/usr/bin/env"
		}

		if failed, output := r.runOutput(ctx, path, args...); failed != "" {
			return &gateway.CommandError{
				Err:    exit.New(exit.Failure, "`"+strings.Join(command.Args, " ")+"` failed ("+failed+")"),
				Output: output,
			}
		}

		return nil
	}
}

// envArgs are env(1)'s arguments that change its environment by changes, where
// an empty value removes the variable.
func envArgs(changes map[string]string) []string {
	var unset, set []string

	for _, name := range slices.Sorted(maps.Keys(changes)) {
		if value := changes[name]; value != "" {
			set = append(set, name+"="+value)
		} else {
			unset = append(unset, "-u", name)
		}
	}

	return append(unset, set...)
}

// finish records the plugin hep installed, removes the hepm server it replaces
// and, with rules, lets Claude Code read Brain.
func (s *setup) finish(ctx context.Context, t *tool, rules bool) error {
	unlock, err := s.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	if err = s.recordPlugin(t); err != nil || !t.plugin.Status().Installed {
		return err
	}

	if err = s.dropStdio(t); err != nil {
		return err
	}

	if !rules {
		return nil
	}

	return s.allowBrainReads(ctx, t)
}

// recordPlugin records the plugin and the marketplace this run brought into the
// tool, also when it failed after that. A marketplace hep added for another
// environment is this one's too, so the last one out removes it. Claude Code's
// are recorded with registerClaudePlugin. The caller holds the gateway lock.
func (s *setup) recordPlugin(t *tool) error {
	now := t.plugin.Status()
	if t.ID == claudeCode || !t.had.Known || t.had.Installed {
		return nil
	}

	var packages []gateway.Package

	add := func(kind, name string) {
		packages = append(packages, gateway.Package{
			Kind: kind, Name: name, Harness: t.Target(), Source: gateway.ClaudeMarketplaceRepo,
		})
	}

	if now.Installed {
		add(gateway.PackagePlugin, t.plugin.ID())
	}

	if now.Marketplace {
		ours := !t.had.Marketplace

		for _, name := range gateway.EnvNames() {
			other, err := gateway.LookupProfile(name)
			if err != nil {
				return err
			}

			installs, err := s.service.Installed(gateway.ProductPlugin, other)
			if err != nil {
				return err
			}

			ours = ours || slices.ContainsFunc(installs, func(i *gateway.Install) bool {
				return i.Target() == t.Target() && hasPackage(i.Packages, gateway.PackagePluginMarketplace)
			})
		}

		if ours {
			add(gateway.PackagePluginMarketplace, gateway.ClaudeMarketplace)
		}
	}

	if len(packages) == 0 {
		return nil
	}

	return s.service.SetPlugin(s.profile, t.Detected, packages)
}

func hasPackage(packages []gateway.Package, kind string) bool {
	return slices.ContainsFunc(packages, func(p gateway.Package) bool { return p.Kind == kind })
}

// replaceSkills removes hepos's own skills an earlier hep installed into the
// tools that have the plugin now: at once, as several tools can share a copy. It
// names a second hepos MCP Gateway or plugin hep did not add.
func (s *setup) replaceSkills(ctx context.Context, tools []*tool) {
	var (
		targets []string
		with    []*tool
	)

	for _, t := range tools {
		if t.err == nil && t.plugin != nil && t.plugin.Status().Installed {
			targets, with = append(targets, t.Target()), append(with, t)
		}
	}

	if len(targets) == 0 {
		return
	}

	unlock, err := s.service.Lock()
	if err == nil {
		defer unlock()

		var removed, notes []string

		removed, notes, err = s.removeOwnSkills(ctx, targets)

		for _, note := range notes {
			s.env.noteOnce("hep: " + note)
		}

		for _, t := range with {
			t.changed = t.changed || slices.ContainsFunc(t.skills, func(p gateway.Package) bool {
				return slices.Contains(removed, p.Name)
			})
		}
	}

	for _, t := range with {
		if len(t.skills) > 0 {
			t.err = err
		}

		s.noteOtherHepm(t)

		if twice := t.plugin.Status().Twice; twice != "" {
			s.env.noteOnce("hep: " + s.label(t.Harness, t.Profile) + " has the hepos plugin twice: " + shorten(twice) +
				"; remove one of them")
		}
	}
}

// noteOtherHepm names the servers in the tool's own configuration that reach
// hepos MCP Gateway besides the plugin's.
func (s *setup) noteOtherHepm(t *tool) {
	receipt, err := s.record(hepm.id, t.Target())
	if err != nil {
		return
	}

	others, err := s.service.OtherHepm(s.profile, t.Detected, receipt)
	if err != nil {
		s.env.noteOnce("hep: could not look for a second hepos MCP Gateway in " + s.label(t.Harness, t.Profile) + ": " +
			shorten(err.Error()))
	}

	for _, other := range others {
		s.env.noteOnce("hep: hepos MCP Gateway is also in " + s.home(other.File) + " as " + shorten(other.Name) +
			", not from hep; remove one of them")
	}
}

// dropStdio removes the hepm server hep added to the tool before: the plugin
// brings it now, signed in by the tool itself.
func (s *setup) dropStdio(t *tool) error {
	return s.dropRecorded(t, hepm.id, "you changed hep's "+hepm.name+" server in "+s.label(t.Harness, t.Profile)+
		", so hep left it; the hepos plugin serves it now")
}

// dropFormer removes the models an earlier build of hep wrote in the tool.
func (s *setup) dropFormer(t *tool) error {
	unlock, err := s.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	if err = s.dropRecorded(t, gateway.ProductGateway, s.formerKept(t)); err != nil {
		return err
	}

	left, err := s.record(gateway.ProductGateway, t.Target())
	s.keyFreed = s.keyFreed || left == nil && t.models != nil && t.models.Auth == gateway.AuthKey

	return err
}

// noteFreedKey says that hep keeps the stored key, once no tool uses it any more
// because this run took out what did.
func (s *setup) noteFreedKey() error {
	if !s.keyFreed {
		return nil
	}

	u := &uninstallation{gatewayRun: s.gatewayRun, keyed: []string{gateway.ProductGateway}}

	kept, err := u.keysLeft(nil)

	for _, line := range u.keptKeyLines(kept) {
		fmt.Fprintln(s.errOut(), line)
	}

	return err
}

// dropRecorded takes what hep recorded of product out of the tool; what the
// person changed stays, and changed says so.
func (s *setup) dropRecorded(t *tool, product, changed string) error {
	recorded, err := s.record(product, t.Target())
	if err != nil || recorded == nil {
		return err
	}

	plan, err := s.service.PlanUninstall(product, s.profile, []string{t.Target()}, s.flags.force)
	if exit.CodeOf(err) == exit.Conflict {
		fmt.Fprintf(s.errOut(), "hep: warning: %s: %s --force\n", changed, s.setUpCommand(t.ID, t.Profile))

		return nil
	}

	if err != nil {
		return err
	}

	if err = s.service.ApplyUninstall(plan); err != nil {
		return err
	}

	t.changed = true
	s.keep(t, plan.Plans)

	return nil
}

// ---------------------------------------------------------------- reporting

type pluginReport struct {
	Installed bool `json:"installed"`
	Changed   bool `json:"changed"`
	// RemoveWith are the tool's own commands that remove a plugin an uninstall
	// leaves, as hep did not install it.
	RemoveWith []string `json:"remove_with,omitempty"`
}

type harnessReport struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Profile is an omp install's profile.
	Profile string `json:"profile,omitempty"`
	// Auth is how the harness reaches the models: login or key.
	Auth string `json:"auth,omitempty"`
	// State is what the run found (stateNew, …); empty for an uninstall.
	State string `json:"state,omitempty"`
	// Files are the ones hep manages; in a dry run, those it would change.
	Files []string `json:"files"`
	// Removed are the parts an uninstall took out.
	Removed []string `json:"removed,omitempty"`
	Changed bool     `json:"changed"`
	// Kept are backups hep leaves for the person to compare and remove.
	Kept []gateway.KeptBackup `json:"kept,omitempty"`
	// SignIn (login mode) is who signs the harness in to hepos (hep or the
	// harness itself), and SignInHow how.
	SignIn    string        `json:"sign_in,omitempty"`
	SignInHow string        `json:"sign_in_how,omitempty"`
	Plugin    *pluginReport `json:"plugin,omitempty"`
	// Error is why this harness failed.
	Error string `json:"error,omitempty"`
}

type installReport struct {
	Env      string `json:"env"`
	Provider string `json:"provider"`
	// Auth is the harnesses' own when they all have the same; else empty.
	Auth      string          `json:"auth,omitempty"`
	Harnesses []harnessReport `json:"harnesses"`
	DryRun    bool            `json:"dry_run"`
}

// report prints what the run did, or would do, and returns the first failure.
func (s *setup) report(tools []*tool, signedIn bool) error {
	failed := s.failures(tools)

	var err error

	switch {
	case jsonOutput(s.cmd):
		err = printJSON(s.cmd, s.jsonReport(tools))
	case s.flags.dryRun:
		s.printChanges(tools)
	default:
		s.printSetUp(tools)
	}

	if !s.flags.dryRun && !signedIn {
		s.noteSignIn(tools)
	}

	return errors.Join(failed, err, s.noteFreedKey())
}

func (s *setup) jsonReport(tools []*tool) installReport {
	report := installReport{
		Env: s.profile.Name, Provider: s.profile.Provider, Auth: commonAuth(tools), DryRun: s.flags.dryRun,
		Harnesses: make([]harnessReport, 0, len(tools)),
	}

	for _, t := range tools {
		entry := harnessReport{
			ID: t.ID, Name: t.Name, Profile: t.Profile, State: t.state, Files: []string{}, Changed: t.changed,
			Kept: t.kept,
		}

		if t.plugin != nil {
			entry.Plugin = &pluginReport{Installed: t.had.Installed, Changed: t.pluginChanged}
			if t.pluginChanged {
				entry.Plugin.Installed = t.plugin.Status().Installed
			}
		}

		if t.Plan != nil {
			entry.Auth = t.auth
		}

		if t.plan != nil {
			for _, plan := range t.plan.Plans {
				entry.Files = append(entry.Files, plan.Files...)
			}

			if t.auth == gateway.AuthLogin {
				entry.SignIn = gateway.LoginSignIn(t.ID, t.Version)
				entry.SignInHow = s.signInHow(t.Detected, s.device)
			}
		}

		if s.flags.dryRun {
			entry.Files, entry.Changed = []string{}, t.pending()
			for _, change := range t.changes() {
				entry.Files = append(entry.Files, change.Path)
			}

			for _, skill := range t.replaced() {
				entry.Files = append(entry.Files, skill.Path)
			}

			if entry.Plugin != nil {
				entry.Plugin.Changed = t.err == nil && t.needsPlugin()
			}
		}

		if t.err != nil {
			entry.Error = t.err.Error()
		}

		report.Harnesses = append(report.Harnesses, entry)
	}

	return report
}

// commonAuth is how all of tools reach the models; "" when they differ.
func commonAuth(tools []*tool) string {
	auth := ""

	for _, t := range tools {
		switch {
		case t.Plan == nil:
		case auth != "" && auth != t.auth:
			return ""
		default:
			auth = t.auth
		}
	}

	return auth
}

// changes are the files hep would change in the tool.
func (t *tool) changes() []*gateway.Change {
	var changes []*gateway.Change

	if t.err != nil {
		return nil
	}

	if t.plan != nil {
		for _, plan := range t.plan.Plans {
			changes = append(changes, plan.Changes...)
		}
	}

	for _, gone := range []*gateway.UninstallPlan{t.stdio, t.former} {
		if gone != nil {
			for _, plan := range gone.Plans {
				changes = append(changes, plan.Changes...)
			}
		}
	}

	return append(changes, t.edits...)
}

// replaced are the skills the plugin replaces that have a place of their own.
func (t *tool) replaced() []gateway.Package {
	if t.err != nil {
		return nil
	}

	return slices.DeleteFunc(slices.Clone(t.skills), func(p gateway.Package) bool { return p.Path == "" })
}

// printChanges is a dry run: the files' diffs, then the tools' commands.
func (s *setup) printChanges(tools []*tool) {
	w := s.out()

	if !slices.ContainsFunc(tools, func(t *tool) bool { return t.err != nil || t.pending() }) {
		fmt.Fprintln(w, "Nothing to change.")
	}

	for _, t := range tools {
		for _, change := range t.changes() {
			fmt.Fprint(w, gateway.Diff(change))
		}
	}

	var removed []string

	for _, t := range tools {
		// Several tools can read one copy.
		for _, skill := range t.replaced() {
			if !slices.Contains(removed, skill.Path) {
				removed = append(removed, skill.Path)
				fmt.Fprintln(w, "would remove: "+skill.Path)
			}
		}

		if t.err != nil || !t.needsPlugin() {
			continue
		}

		commands := t.plugin.InstallCommands()
		if t.ID == claudeCode && !t.had.Outdated {
			commands = claudePluginCommands(t)
		}

		for _, command := range commands {
			fmt.Fprintln(w, "would run: "+strings.Join(command.Args, " "))
		}
	}

	for _, t := range tools {
		if t.err != nil || !t.ModelsLater {
			continue
		}

		fmt.Fprintln(w, "note: "+modelsLater(t.Harness))

		if t.formerStays {
			fmt.Fprintln(w, "note: "+s.formerKept(t)+": "+s.setUpCommand(t.ID, t.Profile)+" --force")
		}

		if t.former != nil {
			for _, plan := range t.former.Plans {
				for _, note := range plan.Notes {
					fmt.Fprintln(w, "note: "+note)
				}
			}
		}
	}
}

// printSetUp is the summary: a line per tool, then what is left to do.
func (s *setup) printSetUp(tools []*tool) {
	w := s.out()

	s.printRows(w, tools, true, func(t *tool) string {
		switch {
		case t.err != nil:
			return oneLine(t.err)
		case t.keeps() != "":
			return t.keeps()
		case !t.changed:
			return "already up to date"
		case t.state == stateNew:
			return "installed" + t.noModelsYet()
		default:
			return "updated" + t.noModelsYet()
		}
	})

	var (
		restart = slices.ContainsFunc(tools, func(t *tool) bool { return t.changed })
		steps   = s.signInSteps(tools)
		lines   []string
	)

	switch {
	case restart && len(steps) > 0:
		lines = append(lines, "Restart them. Then sign in once inside:")
	case restart:
		lines = append(lines, "Restart them.")
	case len(steps) > 0:
		lines = append(lines, "Sign in once inside:")
	}

	lines = append(lines, steps...)

	for _, t := range tools {
		if t.ID == codex && t.err == nil && t.changed {
			lines = append(lines, s.codexStart(t))
		}
	}

	if len(lines) > 0 {
		fmt.Fprintln(w, "\n"+strings.Join(lines, "\n"))
	}

	for _, t := range tools {
		if t.ID == claudeCode && t.err == nil && t.changed {
			s.warnNoClaudeModel(s.modelsOf(t))
			s.noteClaudeContext(t.plan)
		}
	}
}

// codexStart is how Codex starts on hepos, and what it does to sign in.
func (s *setup) codexStart(t *tool) string {
	line := "Codex uses hepos with `codex --profile " + s.profile.Provider + "`"
	if t.plan.CodexDefault {
		line = "Codex uses hepos by default"
	}

	if t.auth == gateway.AuthLogin && gateway.LoginSignIn(t.ID, t.Version) == gateway.SignInHarness {
		line += "; it " + codexSignInHow(s.device)
	}

	return line + "."
}

// signInSteps are the sign-ins left to do inside the tools, a line per
// command. A tool whose extension reports a sign-in needs none.
func (s *setup) signInSteps(tools []*tool) []string {
	commands := []string{"/login", "/connect"}
	names := map[string][]string{}

	for _, t := range tools {
		command := map[string]string{ompHarness: commands[0], "pi": commands[0], openCode: commands[1]}[t.ID]
		if command == "" || !t.uses(gateway.AuthLogin) {
			continue
		}

		if install, err := s.record(gateway.ProductGateway, t.Target()); err == nil && install != nil {
			report, err := gateway.ReadExtensionStatus(s.service.Dir, s.profile, install)
			if err == nil && report != nil && report.SignedIn {
				continue
			}
		}

		names[command] = append(names[command], s.label(t.Harness, t.Profile))
	}

	var steps []string

	// The commands stand in one column, after the longest list.
	width := len("Claude Code")
	for _, command := range commands {
		width = max(width, style.Width(andList(names[command])))
	}

	for _, command := range commands {
		if len(names[command]) > 0 {
			steps = append(steps, "  "+pad(andList(names[command]), width)+"  "+command)
		}
	}

	return steps
}

// noteSignIn says which tools wait for hep's own sign-in.
func (s *setup) noteSignIn(tools []*tool) {
	var names []string

	for _, t := range tools {
		if t.uses(gateway.AuthLogin) && t.RunsHep(gateway.AuthLogin) {
			names = append(names, t.Name)
		}
	}

	if len(names) == 0 {
		return
	}

	verb := " sign in"
	if len(names) == 1 {
		verb = " signs in"
	}

	fmt.Fprintln(s.errOut(), "hep: "+andList(names)+verb+" to hepos through hep; run `hep login "+
		"--env "+s.profile.Name+"`")

	for _, t := range tools {
		if t.err == nil && t.listed() {
			fmt.Fprintln(s.errOut(), "hep: then `"+s.refreshCommand(t.ID)+"` sets up "+t.Name+"'s models")
		}
	}
}

// printRows prints a line per tool: its icon, its name and text. The icon is
// what the run did once done, else the tool's state.
func (s *setup) printRows(w io.Writer, tools []*tool, done bool, text func(*tool) string) {
	width := 0
	for _, t := range tools {
		width = max(width, ansi.StringWidth(s.label(t.Harness, t.Profile)))
	}

	for _, t := range tools {
		icon := stateMarks[t.state]

		switch {
		case t.err != nil:
			icon = failedMark
		case done && !t.changed:
			icon = stateMarks[stateCurrent]
		case done && t.state != stateNew:
			icon = stateMarks[stateUpdate]
		}

		name := s.label(t.Harness, t.Profile)
		fmt.Fprintf(w, "%s %s%s  %s\n", icon.in(style.UTF8(s.env.Source)), name,
			strings.Repeat(" ", width-ansi.StringWidth(name)), text(t))
	}
}

// label is a tool in a list: its name, with an omp profile that is not the
// default one.
func (r *gatewayRun) label(harness gateway.Harness, profile string) string {
	name := strings.TrimPrefix(harness.Name, "GitHub ")

	switch {
	case profile == "" || profile == gateway.DefaultOMPProfile:
		return name
	case style.UTF8(r.env.Source):
		return name + " · " + profile
	default:
		return name + " - " + profile
	}
}

// pluginLimit bounds each command of a tool that installs or removes the
// plugin: it clones a repository, for which Claude Code allows two minutes.
const pluginLimit = 3 * time.Minute
