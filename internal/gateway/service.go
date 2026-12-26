package gateway

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/version"
)

// Service installs, inspects and removes hepos Gateway configuration.
type Service struct {
	Source config.Source
	HTTP   *http.Client
	Now    func() time.Time
	// Sleep waits between device sign-in polls; Hostname names this device
	// to the issuer.
	Sleep    func(ctx context.Context, d time.Duration) error
	Hostname func() (string, error)
	Run      Runner
	Store    credentials.Store
	// Dir is hep's configuration directory (~/.config/hep).
	Dir string
	// SessionDir and SessionStore hold the OS account's sign-in state.
	// Store and Dir remain configuration-scoped for keys and installs.
	SessionDir   string
	SessionStore credentials.Store
	// Self is this hep executable.
	Self string
	// Cwd is the working directory (--scope project).
	Cwd string
	// Warn receives warnings about hep's own state (nil: none are shown).
	Warn func(text string)
	// locked is whether this process holds the gateway lock (Lock).
	locked atomic.Bool
	// markers are the OS credential store markers this process made durable.
	markers atomic.Pointer[xsync.Map[string, struct{}]]
}

// loadManifest loads the manifest, warning when it set aside one of an
// earlier version that held installs.
func (s *Service) loadManifest() (*Manifest, error) {
	manifest, err := loadManifest(s.Dir)
	if err == nil && manifest.discarded && s.Warn != nil {
		s.Warn(discardedWarning(manifestPath(s.Dir)))
	}

	return manifest, err
}

// errUnlocked is a write without the gateway lock.
var errUnlocked = errors.New("gateway: Lock must be held from planning to applying")

// Lock takes hep's gateway lock, which serializes every command that
// changes harness files: hold it from PlanInstall or PlanUninstall through
// Apply or ApplyUninstall, so no other hep process plans against files or a
// manifest this one is about to change. It waits up to 30 seconds for
// another hep process. The returned function releases it.
func (s *Service) Lock() (func(), error) {
	return s.LockWithin(lockWait)
}

// LockWithin is Lock waiting at most wait for another hep process.
func (s *Service) LockWithin(wait time.Duration) (func(), error) {
	file, err := lock(s.Dir, wait)
	if err != nil {
		return nil, err
	}

	s.locked.Store(true)

	return func() {
		s.locked.Store(false)
		unlock(file)
	}, nil
}

// NewService builds a Service for source with the OS credential store.
func NewService(source config.Source, ring credentials.Keyring, self, cwd string) (*Service, error) {
	dir, err := source.Dir()
	if err != nil {
		return nil, err
	}

	return &Service{
		Source: source,
		HTTP: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Now:      time.Now,
		Sleep:    Sleep,
		Hostname: os.Hostname,
		Run:      ExecRunner(source),
		Store:    credentials.New(ring, filepath.Join(dir, "credentials")),
		Dir:      dir,
		Self:     self,
		Cwd:      cwd,
	}, nil
}

// CheckProjectScope refuses a --scope project install while hep's
// configuration directory resolves inside the project (the enclosing Git
// worktree, else the working directory): the manifest and backups hep writes
// there would land in the worktree, where they could be committed.
func (s *Service) CheckProjectScope() error {
	dir, err := resolve(s.Dir)
	if err != nil {
		return err
	}

	cwd, err := resolve(s.Cwd)
	if err != nil {
		return err
	}

	project := worktreeRoot(cwd)

	if rel, err := filepath.Rel(project, dir); err == nil && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return exit.New(exit.Blocked, "hep's configuration directory "+s.Dir+" is inside the project "+project+
			", so its manifest and backups would land there; set XDG_CONFIG_HOME outside the project and re-run")
	}

	return nil
}

// worktreeRoot is the nearest directory from dir up holding a .git directory
// or file (a linked worktree's), or dir when none does.
func worktreeRoot(dir string) string {
	for current := dir; ; current = filepath.Dir(current) {
		if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			return current
		}

		if filepath.Dir(current) == current {
			return dir
		}
	}
}

// InstallRequest is one product's part of `hep install`.
type InstallRequest struct {
	Profile     Profile
	Auth        string
	Scope       string
	Harnesses   []Detected
	Models      []Model
	Key         []byte
	MakeDefault bool
	Force       bool
	// CodexFileStore lets Codex's native sign-in keep its tokens in a
	// mode-0600 file (no OS keyring).
	CodexFileStore bool
	// CodexDevice and CodexCatalog are what the issuer and the gateway answered
	// for Codex (PlanInput).
	CodexDevice  bool
	CodexCatalog CodexCatalog
	// Product is the hepos product installed (ProductGateway for hepos
	// Gateway). Another product's values are planned by Items instead of
	// each harness's Plan; each product's installs are recorded and listed
	// apart.
	Product string
	Items   func(in PlanInput, d Detected) ([]Item, error)
	// ModelsUnlisted: the gateway's model listing could not be read; the
	// models hep writes for a harness (ModelValue: Claude Code, Copilot CLI)
	// stay as the previous install left them.
	ModelsUnlisted bool
	// KeepClaudeMarketplace: Claude Code did not move the hepos marketplace
	// (PlanInput).
	KeepClaudeMarketplace bool
	// ClaudeCacheHour: the person agreed to Claude Code's one-hour prompt cache
	// (PlanInput).
	ClaudeCacheHour bool
	// NoPlugin leaves the hepos plugin's settings (Claude Code's marketplace
	// entry and enabled plugin) as they are.
	NoPlugin bool
	// Only, when set, makes an install of a harness with ModelValue change
	// only the values it reports (ModelValue for a model refresh,
	// ClaudeDirectValue for Claude Code's direct-session settings); every
	// other value stays as it is.
	Only func(ValueRecord) bool
}

// HarnessPlan is the changes for one harness.
type HarnessPlan struct {
	records map[string]*FileRecord
	Detected
	Changes []*Change
	Files   []string
	// Kept are the backups hep leaves in place because applying the plan
	// does not restore their files byte for byte.
	Kept []KeptBackup
	// Notes say what else it leaves.
	Notes []string
}

// KeptBackup is a backup of File that hep no longer tracks; the person
// compares and removes it.
type KeptBackup struct {
	File   string `json:"file"`
	Backup string `json:"backup"`
	// Changed is a backup changed after hep read it, which hep therefore
	// did not delete after restoring File from what it read.
	Changed bool `json:"changed,omitempty"`
}

// InstallPlan is every change an install makes; nothing is written until
// Apply.
type InstallPlan struct {
	manifest *Manifest
	Profile  Profile
	Request  InstallRequest
	Plans    []HarnessPlan
	// Warnings are about the hep executable the harnesses will run, and
	// settings hep left out.
	Warnings []string
	// Notes are what the person should know that is no fault.
	Notes []string
	// CodexDefault is whether hepos becomes the default for all of Codex, not
	// only for `codex --profile`.
	CodexDefault bool
}

// Changed reports whether applying the plan writes anything.
func (p *InstallPlan) Changed() bool {
	for _, plan := range p.Plans {
		if len(plan.Changes) > 0 {
			return true
		}
	}

	return false
}

// PlanInstall computes an install without writing anything.
func (s *Service) PlanInstall(ctx context.Context, request InstallRequest) (*InstallPlan, error) {
	if request.Product == "" {
		return nil, errors.New("install request names no product")
	}

	manifest, err := s.loadManifest()
	if err != nil {
		return nil, err
	}

	// A command that will write (it holds the lock) waits for earlier
	// writes to settle.
	if s.locked.Load() {
		if err = manifest.unsettled(); err != nil {
			return nil, err
		}
	}

	home, err := s.Source.Home()
	if err != nil {
		return nil, err
	}

	// Only harnesses that run hep get its path, so only they need it safe.
	var (
		shell, path string
		warnings    []string
	)

	gatewayProduct := request.Product == ProductGateway

	runsHep := func(d Detected) bool {
		switch request.Product {
		case ProductGateway:
			// A refresh of some values writes no command that runs hep.
			return request.Only == nil && d.RunsHep(request.Auth)
		case ProductRegistry, ProductBrain:
			// Their configuration names tools, never hep.
			return false
		default:
			return true
		}
	}

	if slices.ContainsFunc(request.Harnesses, runsHep) {
		if shell, path, warnings, err = HepCommand(s.Source, s.Self); err != nil {
			return nil, err
		}
	}

	input := PlanInput{
		Source: s.Source, HepCommand: shell, HepPath: path, Home: home, Cwd: s.Cwd, ConfigDir: s.Dir,
		CredentialsDir: filepath.Join(s.Dir, "credentials"), Profile: request.Profile, Auth: request.Auth,
		Scope: request.Scope, Models: request.Models, Key: request.Key, MakeDefault: request.MakeDefault,
		CodexFileStore: request.CodexFileStore, ModelsUnlisted: request.ModelsUnlisted,
		CodexDevice: request.CodexDevice, CodexCatalog: request.CodexCatalog,
	}

	plan := &InstallPlan{manifest: manifest, Profile: request.Profile, Request: request, Warnings: warnings}

	input.Warn = func(text string) { plan.Warnings = append(plan.Warnings, text) }

	var conflictErrs []error

	for _, detected := range request.Harnesses {
		if gatewayProduct && detected.ID == "claude-code" && request.Scope == ScopeProject {
			settings, err := ClaudeUserSettings(s.Source, home)
			if err != nil {
				return nil, err
			}

			input.ClaudeContextSet = false

			for _, file := range []string{settings, claudeSharedSettings(s.Cwd)} {
				set, err := manifest.personalClaudeContext(file)
				if err != nil {
					return nil, err
				}

				input.ClaudeContextSet = input.ClaudeContextSet || set
			}
		}

		if gatewayProduct && detected.ID == "codex" && request.Auth == AuthKey {
			if input.CodexInstructions, err = CodexInstructions(ctx, s.Run, detected.Path); err != nil {
				return nil, err
			}
		}

		if (detected.Profile == "") == ompProfiled(detected.ID) {
			return nil, errors.New("install request: " + detected.Name + " names no profile, or one it has none of")
		}

		input.Version, input.HarnessProfile = detected.Version, detected.Profile
		// Only Claude Code's own command moves the marketplace.
		input.KeepClaudeMarketplace = request.Only == nil && (request.KeepClaudeMarketplace || detected.Path == "")

		key := installKey(request.Product, request.Profile.Name, detected.Target())
		previous := manifest.Installs[key]
		gatewayCodex := gatewayProduct && detected.ID == "codex"

		if input.ClaudeCacheHour = request.ClaudeCacheHour; !input.ClaudeCacheHour {
			if input.ClaudeCacheHour, err = keepsClaudeCache(previous); err != nil {
				return nil, err
			}
		}

		if gatewayCodex {
			if err = readCodex(previous, &input); err != nil {
				return nil, err
			}
		}

		if request.Only == nil && !request.NoPlugin {
			if previous, err = releaseClaudePlugin(previous); err != nil {
				return nil, err
			}
		}

		planItems := detected.Plan
		if request.Items != nil {
			planItems = func(in PlanInput) ([]Item, error) { return request.Items(in, detected) }
		}

		items, err := planItems(input)
		if err != nil {
			return nil, err
		}

		if gatewayCodex {
			items = slices.DeleteFunc(items, func(it Item) bool { return webSearchOffElsewhere(manifest, key, it) })
		}

		keep := modelKeep(request, detected)
		if gatewayCodex && input.CodexModel == "" {
			// Nothing for hep's profile to inherit.
			keep = nil
		}

		if keep != nil && request.Only == nil && previous != nil &&
			!s.TargetsCurrentConfig(previous, request.Profile) {
			// The install leaves its earlier file, where models kept without
			// their provider would break the harness.
			keep = nil
		}

		if request.Only != nil {
			if keep == nil {
				return nil, errors.New("install request: " + detected.Name + " has nothing to refresh on its own")
			}

			items = slices.DeleteFunc(items, func(it Item) bool { return !request.Only(it.record()) })
		}

		if request.NoPlugin {
			models := keep
			keep = func(v ValueRecord) bool { return claudePluginValue(v) || models != nil && models(v) }
			items = slices.DeleteFunc(items, func(it Item) bool { return claudePluginValue(it.record()) })
		}

		if gatewayProduct && detected.ID == "omp" {
			if icon := planOMPIcon(input, previous); icon != nil {
				items = append(icon, items...)
			} else {
				rest := keep
				keep = func(v ValueRecord) bool { return ompIconValue(v) || rest != nil && rest(v) }
			}
		}

		taken, env, err := claimed(manifest, key, items)
		if err != nil {
			return nil, err
		}

		if len(taken) > 0 {
			conflictErrs = append(conflictErrs, exit.With(exit.Conflict,
				&ClaimedError{Env: env, label: detected.Label(), found: taken}))

			continue
		}

		out, err := planInstallKeeping(previous, items, request.Force, keep)
		if err != nil {
			if exit.CodeOf(err) == exit.Conflict {
				conflictErrs = append(conflictErrs, err)

				continue
			}

			return nil, err
		}

		if gatewayCodex && request.Auth == AuthLogin {
			if err = codexEffectiveCatalog(out.changes, items); err != nil {
				return nil, err
			}
		}

		if gatewayCodex {
			notes, err := finishCodex(input, previous, out)
			if err != nil {
				return nil, err
			}

			plan.Notes = append(plan.Notes, notes...)

			if home, err := codexHome(input); err == nil {
				plan.CodexDefault = input.MakeDefault || codexProfileIsDefault(input, home)
			}
		}

		if gatewayProduct && detected.ID == "opencode" && request.Auth == AuthLogin && !request.Force {
			if err = s.keepOpenCodeTarget(previous, request.Profile, items); err != nil {
				return nil, err
			}
		}

		files := make([]string, 0, len(out.records))
		for _, value := range items {
			if !contains(files, value.File) {
				files = append(files, value.File)
			}
		}

		plan.Plans = append(plan.Plans, HarnessPlan{
			Detected: detected,
			Changes:  out.changes,
			Files:    files,
			records:  out.records,
			Kept:     out.kept,
			Notes:    out.notes,
		})
	}

	if len(conflictErrs) > 0 {
		return nil, errors.Join(conflictErrs...)
	}

	return plan, nil
}

// ModelValue is what reports the values of a Gateway install of harness id
// that hold the workspace's models, for a harness that does not list them
// itself; nil for one that does.
func ModelValue(id string) func(ValueRecord) bool {
	switch id {
	case "claude-code":
		return ClaudeModelValue
	case "copilot":
		return copilotModelValue
	default:
		return nil
	}
}

// modelKeep is what a Gateway install of a harness with ModelValue leaves as
// it is: every value but the refreshed ones in a partial refresh, the models
// when the listing could not be read.
func modelKeep(request InstallRequest, detected Detected) func(ValueRecord) bool {
	models := ModelValue(detected.ID)

	switch {
	case request.Product == ProductGateway && detected.ID == "codex" && request.Auth == AuthLogin &&
		!request.MakeDefault && len(request.CodexCatalog.Models) == 0:
		return codexModelValue
	case request.Product != ProductGateway || models == nil:
		return nil
	case request.Only != nil:
		return func(v ValueRecord) bool { return !request.Only(v) }
	case request.ModelsUnlisted:
		return models
	default:
		return nil
	}
}

// SharedOMPDir refuses omp profiles whose agent directories are one (a
// PI_CODING_AGENT_DIR pointing into a named profile): their installs would
// write the same files, and the second would fail after the first landed.
func SharedOMPDir(source config.Source, home string, harnesses []Detected) error {
	seen := map[string]string{}

	for _, d := range harnesses {
		if !ompProfiled(d.ID) || d.Profile == "" {
			continue
		}

		dir, err := OMPAgentDir(source, home, d.Profile)
		if err != nil {
			return err
		}

		dir = resolvedOrClean(dir)
		if other, ok := seen[dir]; ok {
			return exit.New(exit.Conflict, "omp profiles "+other+" and "+d.Profile+" use one agent directory ("+
				dir+"); pick one of them with --omp-profile")
		}

		seen[dir] = d.Profile
	}

	return nil
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}

	return false
}

// Apply writes the plan and records it in the manifest. The caller holds
// Lock from PlanInstall on. A harness lock hep could not release after its
// write landed is reported once everything else is done.
func (s *Service) Apply(plan *InstallPlan) (err error) {
	if !s.locked.Load() {
		return errUnlocked
	}

	now := s.Now()
	manifest := plan.manifest

	defer func() { err = errors.Join(err, manifest.releaseErr()) }()

	for i := range plan.Plans {
		harness := &plan.Plans[i]
		key := installKey(plan.Request.Product, plan.Profile.Name, harness.Target())
		install := manifest.Installs[key]

		if install == nil {
			install = &Install{InstalledAt: now.UTC()}
		}

		if install.Files == nil {
			install.Files = map[string]*FileRecord{}
		}

		install.Product = plan.Request.Product
		install.Harness, install.Env, install.Auth = harness.ID, plan.Profile.Name, plan.Request.Auth
		install.HarnessProfile = harness.Profile
		install.Scope, install.HepVersion = plan.Request.Scope, version.Current().Version
		install.HarnessVersion = harness.Version.String()

		gatewayLogin := plan.Request.Product == ProductGateway && plan.Request.Auth == AuthLogin

		// Another product in login mode runs on hep's sign-in (`hep mcp
		// serve`); the Gateway's harnesses may sign in themselves.
		install.SignIn = ""

		switch {
		case gatewayLogin:
			install.SignIn = LoginSignIn(harness.ID, harness.Version)
		case plan.Request.Auth == AuthLogin:
			install.SignIn = SignInHep
		}

		install.StoreEnv = nil
		if gatewayLogin && harness.ID == "opencode" {
			install.StoreEnv = s.openCodeEnv()
		}

		manifest.Installs[key] = install
		before := install.records()

		if err := manifest.applyChanges(s.Dir, install, harness.Changes, now); err != nil {
			return err
		}

		install.Files = harness.records

		for path, record := range before {
			manifest.passOn(path, record, install.Files[path])
		}

		// An install that manages nothing any more is none.
		if len(install.Files) == 0 && len(install.Packages) == 0 {
			delete(manifest.Installs, key)
		}

		err := manifest.save(s.Dir)
		harness.Kept, manifest.spared = append(harness.Kept, manifest.spared...), nil

		if err != nil {
			return err
		}
	}

	return nil
}

// UninstallPlan removes installs.
type UninstallPlan struct {
	manifest *Manifest
	Profile  Profile
	// Product is the product removed.
	Product string
	Plans   []HarnessPlan
}

// Changed reports whether applying the plan writes anything.
func (p *UninstallPlan) Changed() bool {
	for _, plan := range p.Plans {
		if len(plan.Changes) > 0 {
			return true
		}
	}

	return false
}

// PlanUninstall computes the removal of product from the named targets
// (harness IDs, or Targets such as "omp:work"; all installed ones when names
// is empty) for one environment.
func (s *Service) PlanUninstall(
	product string,
	profile Profile,
	names []string,
	force bool,
) (*UninstallPlan, error) {
	manifest, err := s.loadManifest()
	if err != nil {
		return nil, err
	}

	// A command that will write (it holds the lock) waits for earlier
	// writes to settle.
	if s.locked.Load() {
		if err = manifest.unsettled(); err != nil {
			return nil, err
		}
	}

	plan := &UninstallPlan{manifest: manifest, Profile: profile, Product: product}

	var conflictErrs []error

	for _, key := range manifest.sortedKeys() {
		install := manifest.Installs[key]
		if install.Product != product || install.Env != profile.Name ||
			(len(names) > 0 && !slices.ContainsFunc(names, install.Matches)) {
			continue
		}

		harness, ok := LookupHarness(install.Harness)
		if !ok {
			// The Registry's install is of its tools (RegistryTools).
			harness = Harness{ID: install.Harness, Name: install.Harness}
		}

		released, err := releaseClaudePlugin(install)
		if err != nil {
			return nil, err
		}

		out, err := planUninstall(released, force)
		if err == nil && product == ProductGateway && install.Harness == "codex" {
			err = releaseCodexProvider(install, profile.Provider, out)
		}

		if err == nil && product == ProductGateway && install.Harness == "grok" {
			err = releaseGrokDefault(profile.Provider, out)
		}

		if err != nil {
			if exit.CodeOf(err) == exit.Conflict {
				conflictErrs = append(conflictErrs, err)

				continue
			}

			return nil, err
		}

		plan.Plans = append(plan.Plans, HarnessPlan{
			Detected: Detected{Harness: harness, Profile: install.HarnessProfile}, Changes: out.changes,
			Files: sortedFiles(install), Kept: out.kept, Notes: out.notes,
		})
	}

	for _, name := range names {
		if !slices.ContainsFunc(slices.Collect(maps.Values(manifest.Installs)), func(install *Install) bool {
			return install.Product == product && install.Env == profile.Name && install.Matches(name)
		}) {
			return nil, exit.New(exit.NotFound, name+" is not installed for --env "+profile.Name)
		}
	}

	if len(conflictErrs) > 0 {
		return nil, errors.Join(conflictErrs...)
	}

	return plan, nil
}

// ApplyUninstall writes the removal and forgets the installs. A backup goes
// only once its file is restored from it byte for byte; the plan's Kept
// lists the others. The caller holds Lock from PlanUninstall on. A harness
// lock hep could not release is reported as by Apply.
func (s *Service) ApplyUninstall(plan *UninstallPlan) (err error) {
	if !s.locked.Load() {
		return errUnlocked
	}

	now := s.Now()
	manifest := plan.manifest

	defer func() { err = errors.Join(err, manifest.releaseErr()) }()

	for i := range plan.Plans {
		harness := &plan.Plans[i]
		key := installKey(plan.Product, plan.Profile.Name, harness.Target())

		install := manifest.Installs[key]
		if install == nil {
			continue
		}

		backups := install.records()

		if err := manifest.applyChanges(s.Dir, install, harness.Changes, now); err != nil {
			return err
		}

		delete(manifest.Installs, key)

		harness.Kept = slices.DeleteFunc(harness.Kept, func(kept KeptBackup) bool {
			return manifest.handOver(kept.File, backups[kept.File])
		})

		for path, record := range backups {
			manifest.passOn(path, record, nil)
		}

		err := manifest.save(s.Dir)
		harness.Kept, manifest.spared = append(harness.Kept, manifest.spared...), nil

		if err != nil {
			return err
		}
	}

	return nil
}

// Installed lists the installs of product for profile.
func (s *Service) Installed(product string, profile Profile) ([]*Install, error) {
	manifest, err := s.loadManifest()
	if err != nil {
		return nil, err
	}

	var installs []*Install

	for _, key := range manifest.sortedKeys() {
		if install := manifest.Installs[key]; install.Product == product && install.Env == profile.Name {
			installs = append(installs, install)
		}
	}

	return installs, nil
}

// ClaudeUserInstall is the hepos Gateway install, of any environment, that
// manages the Claude Code user settings file settings, by path or resolved
// target (nil when none).
func (s *Service) ClaudeUserInstall(settings string) (*Install, error) {
	manifest, err := s.loadManifest()
	if err != nil {
		return nil, err
	}

	target, err := resolve(settings)
	if err != nil {
		return nil, err
	}

	for _, key := range manifest.sortedKeys() {
		install := manifest.Installs[key]
		if install.Product != ProductGateway || install.Harness != "claude-code" || install.Scope != ScopeUser {
			continue
		}

		path := claudeSettingsPath(install)
		if path == "" {
			continue
		}

		if path == settings || install.Files[path].Target == target {
			return install, nil
		}
	}

	return nil, nil
}

// Drift lists the managed values of install that changed since hep wrote
// them, files that are gone, and credential files that are no longer
// private.
func Drift(install *Install) []string {
	drift, _ := inspectDrift(install, false)

	return drift
}

// inspectDrift can separate a changed Codex provider selection from
// configuration damage. Status and installers still see all managed edits.
func inspectDrift(install *Install, separateSelection bool) ([]string, bool) {
	var drift []string

	otherProvider := false

	for _, path := range sortedFiles(install) {
		record := install.Files[path]

		content, exists, _, err := readFile(path)
		if err != nil || !exists {
			if !record.yields() {
				drift = append(drift, path+" (missing)")
			}

			continue
		}

		// Pointing Codex at another provider changes its selection keys
		// together; that is a choice, not damage to hep's provider.
		elsewhere := separateSelection && install.Harness == "codex" && codexSelectsElsewhere(record.Values, content)

		if slices.ContainsFunc(record.Values, func(v ValueRecord) bool { return v.Secret }) &&
			privateFileError(path) != nil {
			drift = append(drift, path+" (not a private mode-0600 file)")
		}

		for _, value := range record.Values {
			current, present, err := getValue(value, content)
			if value.yields() || err == nil && present && digest(current) == value.Hash {
				continue
			}

			if elsewhere && codexSelectionKey(value) {
				otherProvider = true

				continue
			}

			drift = append(drift, describe(path, value))
		}
	}

	return drift, otherProvider
}

// codexSelectionKeys are the top-level config.toml keys hep sets to select
// its provider (codexItems): model_provider, and the model and catalog that
// go with it.
var codexSelectionKeys = []string{"model_provider", "model", "model_catalog_json", "web_search"}

func codexSelectionKey(value ValueRecord) bool {
	return value.Kind == KindTOMLKey && len(value.Path) == 1 && slices.Contains(codexSelectionKeys, value.Path[0])
}

// codexSelectsElsewhere reports whether the file's model_provider, managed
// by hep, now names another provider or is gone (Codex's built-in one).
func codexSelectsElsewhere(values []ValueRecord, content []byte) bool {
	for _, value := range values {
		if value.Kind != KindTOMLKey || len(value.Path) != 1 || value.Path[0] != "model_provider" {
			continue
		}

		current, present, err := getValue(value, content)

		return err == nil && (!present || digest(current) != value.Hash && len(current) > 2 && current[0] == '"')
	}

	return false
}

// Detect finds the harnesses on PATH.
func (s *Service) Detect(ctx context.Context) []Detected {
	return Detect(ctx, s.Source, s.Run)
}

// Getwd is the working directory for --scope project.
func Getwd() (string, error) { return os.Getwd() }

// keepOpenCodeTarget refuses re-installing OpenCode into the same plugin
// directory while it would now use another credential database than the
// recorded one (where its sign-ins are): signing out later must reach them.
func (s *Service) keepOpenCodeTarget(previous *Install, profile Profile, items []Item) error {
	if previous == nil || previous.Auth != AuthLogin || previous.StoreEnv == nil {
		return nil
	}

	// The same plugin directory, also when reached through another symlink.
	dir := resolvedOrClean(InstalledExtensionDir(previous, profile))

	if !slices.ContainsFunc(items, func(it Item) bool { return resolvedOrClean(filepath.Dir(it.File)) == dir }) {
		return nil
	}

	if changed := s.openCodeTargetChange(previous); changed != "" {
		return exit.New(exit.Blocked, "OpenCode would now use another credential database than its sign-ins are "+
			"in: "+changed+"; run with the environment it was installed with, sign it out first "+
			"(hep uninstall --logout --harness opencode), or pass --force")
	}

	return nil
}

// resolvedOrClean is path with its symlinks resolved, or cleaned when it
// cannot be resolved.
func resolvedOrClean(path string) string {
	if resolved, err := resolve(path); err == nil {
		return resolved
	}

	return filepath.Clean(path)
}
