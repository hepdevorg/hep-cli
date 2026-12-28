package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/mod/semver"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// PluginStatus is what a tool has of the hepos plugin for an environment.
type PluginStatus struct {
	// Version is the installed plugin's release (0.12.1); "" where it tells none.
	Version string
	// Replaces is another environment's plugin that installing would replace, as
	// a noun phrase: Pi holds one hepos plugin. "" otherwise.
	Replaces string
	// Twice names the copies, as a noun phrase, when the tool loads the plugin
	// from more than one source; "" normally.
	Twice string
	// Installed is whether the environment's plugin is installed.
	Installed bool
	// Marketplace is whether the tool has a hepos marketplace, with or without
	// the plugin; in Claude Code, whether it added one from ClaudeMarketplaceRepo.
	Marketplace bool
	// Own is whether it is from a source of the person's own, so that Remove
	// leaves it.
	Own bool
	// Current is whether hep has nothing to do for it: all of it is from
	// ClaudeMarketplaceRepo, updates from there and is not Outdated, or it is
	// from a source of the person's own (a fork, a local checkout), which hep
	// never replaces.
	Current bool
	// Outdated is whether it is from ClaudeMarketplaceRepo and an update can bring
	// a newer one (Want).
	Outdated bool
	// Pin is the tag or commit the person keeps an Own plugin of
	// ClaudeMarketplaceRepo at; "" for none.
	Pin string
	// Leave is whether hep neither installs nor updates it, though it is missing:
	// Claude Code's hepos marketplace is the person's own.
	Leave bool
	// Mismatched is whether Claude Code does not load it, because the settings name
	// another source for its marketplace than the one it was added from.
	Mismatched bool
	// Known is false when the tool's files could not be read or have a format
	// hep does not know. That never means the plugin is absent.
	Known bool
}

// PluginCommand is one command of a tool.
type PluginCommand struct {
	// Env adds to the command's environment, or removes the names with "".
	Env map[string]string
	// Args starts with the program's bare name, to look up on the PATH.
	Args []string
}

// CommandError is a PluginCommand that failed, with all it printed.
type CommandError struct {
	Err    error
	Output string
}

func (e *CommandError) Error() string { return e.Err.Error() }

func (e *CommandError) Unwrap() error { return e.Err }

// PluginNotOut reports whether err is a tool's word that the published hepos plugin
// has no folder for it, as before its first release for that tool. Trying again does
// not help then.
func PluginNotOut(err error) bool {
	failed, ok := errors.AsType[*CommandError](err)

	return ok && strings.Contains(failed.Output, "not found in source")
}

// Plugin is how one tool installs an environment's hepos plugin.
type Plugin struct {
	source config.Source
	tool   pluginTool
	home   string
	// name is the plugin's own name (hep, hep-qa), and ref its git ref in Pi.
	name, ref string
	env       string
	// newest is the newest published release hep knows of (vX.Y.Z; "" for none),
	// and checked whether it was looked up just now.
	newest   string
	checked  bool
	detected Detected
}

// pluginTool is what differs between the tools. install and remove are the
// commands for a state; clone is where Kiro's install clones the repository.
type pluginTool struct {
	read    func(p *Plugin) (pluginState, error)
	install func(p *Plugin, state pluginState, clone string) []PluginCommand
	remove  func(p *Plugin, state pluginState) []PluginCommand
	// leave removes the hepos marketplace (nil: the tool has none).
	leave func(p *Plugin) PluginCommand
}

// MinPlugin is the oldest hepos plugin this hep works with: the first that calls
// `hep brain scopes`. Every package from before 0.12.1, the first to tell its release in a
// file (pluginVersion), is older.
const MinPlugin = "v0.17.0"

// pluginState is what a tool's files say.
type pluginState struct {
	version string
	// repo is the repository that the installed plugin's manifest names.
	repo string
	// replaces is PluginStatus's, which a current plugin has none of.
	replaces string
	// former and entries are the plugin's packages in OpenCode's and Pi's
	// configuration, as their remove commands take them: from the former
	// repository, and from ClaudeMarketplaceRepo.
	former, entries []string
	// copies are the sources the tool loads the plugin from, but for the
	// former repository.
	copies    []string
	installed bool
	// current is whether it is from the right repository, and outdated
	// whether that one has a newer release.
	current, outdated bool
	// own is whether the plugin, or the hepos marketplace, is from a source of
	// the person's own, or kept at pin.
	own bool
	pin string
	// disabled is whether Grok Build's configuration turns the plugin off, which
	// it does not take back when the plugin goes or comes.
	disabled bool
	// leave and mismatched are PluginStatus's.
	leave, mismatched bool
	// marketplace is whether the tool has a hepos marketplace, moved whether
	// it is not the former repository, and shared whether another plugin of it
	// is installed.
	marketplace, moved, shared bool
}

// The tools with a hepos plugin that hep reads, by harness ID. hep installs
// Claude Code's with its own code.
var pluginTools = map[string]pluginTool{
	"omp":         {readOMPPlugin, installOMPPlugin, removeOMPPlugin, leaveOMPMarketplace},
	"claude-code": {read: readClaudePlugin, install: updateClaudePlugin},
	"codex":       {readCodexPlugin, installCodexPlugin, removeCodexPlugin, leaveMarketplace("codex")},
	"opencode":    {readOpenCodePlugin, installOpenCodePlugin, removeOpenCodePlugin, nil},
	"pi":          {readPiPlugin, installPiPlugin, removePiPlugin, nil},
	"copilot":     {readCopilotPlugin, installCopilotPlugin, removeCopilotPlugin, leaveMarketplace("copilot")},
	"antigravity": {readAntigravityPlugin, installAntigravityPlugin, removeAntigravityPlugin, nil},
	"kiro":        {readKiroPlugin, installKiroPlugin, removeKiroPlugin, nil},
	"grok":        {readGrokPlugin, installGrokPlugin, removeGrokPlugin, nil},
}

// pluginRepoURL is ClaudeMarketplaceRepo's address.
const pluginRepoURL = "https://github.com/" + ClaudeMarketplaceRepo

// PluginFor is the hepos plugin for profile in d (for omp, in d's omp
// profile); false for a harness hep does not install it into.
func PluginFor(source config.Source, home string, profile Profile, d Detected) (*Plugin, bool) {
	tool, ok := pluginTools[d.ID]
	if !ok {
		return nil, false
	}

	name, _, _ := strings.Cut(ClaudePlugin(profile), "@")
	p := &Plugin{source: source, tool: tool, home: home, name: name, env: profile.Name, detected: d}

	if profile.Name != DefaultEnv {
		p.ref = "pi-" + profile.Name
	}

	return p, true
}

// ID is the plugin's ID in the hepos marketplace (hep@hepos, hep-qa@hepos).
func (p *Plugin) ID() string { return p.name + "@" + ClaudeMarketplace }

// Want makes a plugin older than release, the newest published one hep knows of
// (vX.Y.Z; "" for none), outdated. Unless hep looked it up just now (checked),
// there can be a newer one, so any plugin older than MinPlugin is outdated too.
func (p *Plugin) Want(release string, checked bool) { p.newest, p.checked = release, checked }

// read is the tool's state. A plugin that tells no version is older than
// MinPlugin, and can be older than the newest one.
func (p *Plugin) read() (pluginState, error) {
	state, err := p.tool.read(p)
	state.outdated = state.installed && state.current && !state.own && (state.version == "" || p.behind(state) != "")

	return state, err
}

// behind is why the installed plugin is not the newest, to follow the tool's
// name; "" when it is, or when hep cannot know.
func (p *Plugin) behind(state pluginState) string {
	has, installed := state.version, "v"+state.version
	if has == "" {
		// Older than MinPlugin, by how much it does not tell.
		has, installed = "one from before "+strings.TrimPrefix(MinPlugin, "v"), MinPlugin+"-0"
	}

	switch {
	case state.version == "" && p.checked && semver.Compare(p.newest, MinPlugin) < 0:
		return ""
	case semver.Compare(installed, p.newest) < 0:
		return " still has " + has + ", and " + strings.TrimPrefix(p.newest, "v") + " is out"
	case !p.checked && semver.Compare(installed, MinPlugin) < 0:
		return " still has " + has + "; this hep needs " + strings.TrimPrefix(MinPlugin, "v") +
			", and could not look up whether that is out"
	}

	return ""
}

// Status reads the tool's files; it starts no program.
func (p *Plugin) Status() PluginStatus {
	state, err := p.read()
	if err != nil {
		return PluginStatus{}
	}

	status := PluginStatus{
		Version:     state.version,
		Installed:   state.installed,
		Current:     state.current && !state.outdated && !state.mismatched,
		Mismatched:  state.mismatched,
		Outdated:    state.outdated,
		Own:         state.installed && state.own,
		Known:       true,
		Marketplace: state.marketplace,
		Pin:         state.pin,
		Leave:       state.leave,
	}
	if len(state.copies) > 1 {
		status.Twice = strings.Join(state.copies, " and ")
	}

	if !state.current {
		status.Replaces = state.replaces
	}

	return status
}

// InstallCommands are the commands Install runs in the present state: none
// when the plugin is current or its state is unknown. They are for showing:
// Kiro's name no real directory for the clone.
func (p *Plugin) InstallCommands() []PluginCommand { return p.installCommands("<temporary directory>") }

// ByHand is InstallCommands as one line for a shell.
func (p *Plugin) ByHand() string {
	commands := p.installCommands("$PWD/hep-plugins")
	parts := make([]string, len(commands))

	for i, c := range commands {
		words := c.Args

		if len(c.Env) > 0 {
			env := []string{"env"}

			for _, name := range slices.Sorted(maps.Keys(c.Env)) {
				if c.Env[name] == "" {
					env = append(env, "-u", name)
				}
			}

			for _, name := range slices.Sorted(maps.Keys(c.Env)) {
				if c.Env[name] != "" {
					env = append(env, name+"="+c.Env[name])
				}
			}

			words = append(env, words...)
		}

		// OpenCode's address has a #.
		for i, word := range words {
			if strings.Contains(word, "#") {
				words[i] = ShellQuote(word)
			}
		}

		parts[i] = strings.Join(words, " ")
	}

	return strings.Join(parts, " && ")
}

func (p *Plugin) installCommands(clone string) []PluginCommand {
	state, err := p.read()
	if err != nil || state.current && !state.outdated {
		return nil
	}

	return p.tool.install(p, state, clone)
}

// InstallChanges are the edits of the tool's files that Install makes itself
// in the present state, besides those of the tool's commands. They are for
// showing.
func (p *Plugin) InstallChanges() ([]*Change, error) {
	state, err := p.read()
	if err != nil {
		return nil, p.unreadable(err)
	}

	if !p.movesCopilot(state) {
		return nil, nil
	}

	change, err := p.copilotMove()
	if err != nil {
		return nil, err
	}

	return []*Change{change}, nil
}

// RemoveCommands are the commands Remove runs in the present state.
func (p *Plugin) RemoveCommands(marketplace bool) []PluginCommand {
	state, err := p.read()
	if err != nil {
		return nil
	}

	return p.removal(state, marketplace)
}

// removal are the commands that remove what is not the person's own, and with
// marketplace the hepos marketplace once no plugin needs it.
func (p *Plugin) removal(state pluginState, marketplace bool) []PluginCommand {
	if p.tool.remove == nil {
		return nil
	}

	var commands []PluginCommand
	if state.installed && (!state.own || len(state.entries)+len(state.former) > 0) {
		commands = p.tool.remove(p, state)
	}

	if marketplace && p.tool.leave != nil && state.marketplace && !state.shared && !state.own {
		commands = append(commands, p.tool.leave(p))
	}

	return commands
}

// Install installs the plugin, updates it, or moves it from the former
// repository, by calling run for each of InstallCommands until one fails. It
// does what the tools' commands leave undone (a link to opencode.json, the
// address of Copilot CLI's marketplace, Kiro's clone). A tool can install from
// an older copy of the marketplace, so hep then updates. What is installed
// afterwards decides, not what a command said: Install fails when it is not from
// ClaudeMarketplaceRepo or not the newest hep knows of.
func (p *Plugin) Install(ctx context.Context, run func(PluginCommand) error) error {
	state, err := p.read()
	if err != nil {
		return p.unreadable(err)
	}

	if state.current && !state.outdated {
		return nil
	}

	if !state.outdated {
		if err = p.install(ctx, state, run); err != nil {
			return err
		}

		if state, err = p.read(); err != nil {
			return p.unreadable(err)
		}
	}

	if !state.current {
		return exit.New(exit.Failure, p.detected.Name+" did not install "+p.name+" from "+ClaudeMarketplaceRepo+
			"; install it yourself: "+pluginRepoURL+"#install")
	}

	if !state.outdated {
		return nil
	}

	failed := p.install(ctx, state, run)

	if state, err = p.read(); err != nil {
		return errors.Join(failed, p.unreadable(err))
	}

	if state.current && !state.outdated {
		return nil
	}

	if behind := p.behind(state); failed == nil && behind != "" {
		return exit.New(exit.Failure, p.detected.Name+behind)
	}

	return failed
}

// newer is whether the plugin is a later release than before.
func (state *pluginState) newer(before pluginState) bool {
	return state.version != "" &&
		(before.version == "" || semver.Compare("v"+state.version, "v"+before.version) > 0)
}

func (p *Plugin) install(
	ctx context.Context, state pluginState, run func(PluginCommand) error,
) (resultErr error) {
	var clone string

	switch p.detected.ID {
	case "copilot":
		if p.movesCopilot(state) {
			if err := p.moveCopilotMarketplace(); err != nil {
				return err
			}
		}
	case "kiro":
		dir, err := os.MkdirTemp(p.source.Get("TMPDIR"), "hep-plugins-")
		if err != nil {
			return err
		}

		defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(dir)) }()

		clone = dir
	case "pi":
		return p.installPi(state, run)
	case "opencode":
		if state.outdated {
			return p.updateOpenCode(ctx, run)
		}
	}

	return p.run(p.tool.install(p, state, clone), run)
}

// Remove removes the plugin, by calling run for each of RemoveCommands until
// one fails, and fails when something of it is still there afterwards. With
// marketplace, for one that hep added, the hepos marketplace goes too unless
// another plugin of it is installed, also when the plugin is already gone. A
// plugin from a source of the person's own stays; kept reports that one is
// there.
func (p *Plugin) Remove(run func(PluginCommand) error, marketplace bool) (kept bool, err error) {
	state, err := p.read()
	if err != nil {
		return false, p.unreadable(err)
	}

	if err = p.run(p.removal(state, marketplace), run); err != nil {
		return false, err
	}

	if state, err = p.read(); err != nil {
		return false, p.unreadable(err)
	}

	if len(p.removal(state, marketplace)) > 0 {
		what := p.name
		if !state.installed {
			what = "the marketplace " + ClaudeMarketplace
		}

		return false, exit.New(exit.Failure, p.detected.Name+" did not remove "+what+"; remove it in "+
			p.detected.Name+" yourself")
	}

	if p.detected.ID == "grok" && !state.installed {
		err = p.forgetGrok()
	}

	return state.installed, err
}

// RemoveChanges are the edits of the tool's files that Remove makes itself in the
// present state, besides those of the tool's commands. They are for showing.
func (p *Plugin) RemoveChanges() ([]*Change, error) {
	state, err := p.read()
	if err != nil {
		return nil, p.unreadable(err)
	}

	if p.detected.ID != "grok" || state.own {
		return nil, nil
	}

	path, before, mode, err := p.grokFile()
	if err != nil {
		return nil, err
	}

	after := p.withoutGrokName(before)
	if bytes.Equal(after, before) {
		return nil, nil
	}

	return []*Change{{
		Path: path, Before: before, After: after, Mode: mode, Existed: true,
		values: []ValueRecord{{Kind: KindTOMLTable, Path: []string{grokPlugins, grokEnabled}}},
	}}, nil
}

func (p *Plugin) unreadable(err error) error {
	return exit.New(exit.Blocked, "hep cannot tell whether "+p.detected.Name+" has the hepos plugin: "+err.Error())
}

// run calls run for each command until one fails, and keeps the links to the
// configuration files of OpenCode and Grok Build, and the person's text in the
// latter's.
func (p *Plugin) run(commands []PluginCommand, run func(PluginCommand) error) (resultErr error) {
	var (
		files []string
		err   error
	)

	switch p.detected.ID {
	case "grok":
		// The text goes back through the link, so after it.
		restore, err := p.keepGrokText()
		if err != nil {
			return err
		}

		defer func() { resultErr = errors.Join(resultErr, restore()) }()

		path, _, _, err := p.grokFile()
		if err != nil {
			return err
		}

		files = []string{path}
	case "opencode":
		if files, err = p.openCodeFiles(); err != nil {
			return err
		}
	}

	for _, file := range files {
		restore, err := p.keepLink(file)
		if err != nil {
			return err
		}

		defer func() { resultErr = errors.Join(resultErr, restore()) }()
	}

	for _, command := range commands {
		if err := run(command); err != nil {
			return err
		}
	}

	return nil
}

// command is a command of the tool that needs no other environment.
func command(args ...string) PluginCommand { return PluginCommand{Args: args} }

// unset is an environment without those of names that source has.
func (p *Plugin) unset(names ...string) map[string]string {
	env := map[string]string{}

	for _, name := range names {
		if _, ok := p.source[name]; ok {
			env[name] = ""
		}
	}

	return env
}

// backUp keeps content, what the tool's file at path has before hep changes
// it, in hep's backups.
func (p *Plugin) backUp(path string, content []byte) error {
	dir, err := p.source.Dir()
	if err != nil {
		return err
	}

	backup, err := backupName(dir, path, time.Now())
	if err != nil {
		return err
	}

	return writeBackup(backup, content)
}

// ---------------------------------------------------------------- reading

// errPluginFormat is a file hep cannot make sense of. It never quotes it: the
// file may hold secrets.
func errPluginFormat(path string) error { return errors.New(path + " has a format hep does not know") }

// readMember reads the member at keys of the JSON file at path into out; it
// is false without the file or the member.
func readMember(path string, out any, keys ...string) (bool, error) {
	content, exists, _, err := readFile(path)
	if err != nil || !exists {
		return false, err
	}

	raw, found, err := edit.JSONGet(content, keys...)
	if err == nil && found {
		err = sonic.ConfigStd.Unmarshal(raw, out)
	}

	if err != nil {
		return false, errPluginFormat(path)
	}

	return found, nil
}

// readRecords is readMember for a tool's own record, which always has the
// member.
func readRecords(path string, out any, key string) error {
	found, err := readMember(path, out, key)
	if err != nil || found {
		return err
	}

	if _, err = os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return errPluginFormat(path)
}

// fromRepo reports whether address names repo: owner/name, a GitHub address,
// or Pi's git: form of one, without its ref.
func fromRepo(address, repo string) bool {
	address = strings.TrimPrefix(strings.TrimPrefix(address, "git:"), "github.com/")

	return marketplaceRepo(map[string]any{"repo": address}) == repo
}

// readManifest reads the installed plugin's own manifest at path into state:
// its version, and whether it is not from the former repository, which every
// manifest named until the plugin moved.
func (state *pluginState) readManifest(path string) error {
	content, exists, _, err := readFile(path)
	if err != nil || !exists {
		return err
	}

	var manifest struct {
		Version    string `json:"version"`
		Repository string `json:"repository"`
	}

	if sonic.ConfigStd.Unmarshal(content, &manifest) != nil {
		return errPluginFormat(path)
	}

	state.version, state.repo = pluginVersion(filepath.Dir(path), manifest.Version), manifest.Repository
	state.current = !fromRepo(manifest.Repository, claudeFormerRepo)

	return nil
}

// pluginVersion is the release of the plugin whose package is in dir: as its
// file version tells it, which every package has from 0.12.1 on, else as told
// elsewhere, where QA's ends in -qa. It is "" for no release.
func pluginVersion(dir, elsewhere string) string {
	if content, _, _, err := readFile(filepath.Join(dir, "version")); err == nil {
		if release := strings.TrimSpace(string(content)); semver.IsValid("v" + release) {
			return release
		}
	}

	if release := strings.TrimSuffix(elsewhere, "-qa"); semver.IsValid("v" + release) {
		return release
	}

	return ""
}

// addMarketplace records the tool's hepos marketplace, added from address at ref.
func (state *pluginState) addMarketplace(address, ref string) {
	state.marketplace = true
	state.moved = !fromRepo(address, claudeFormerRepo)
	state.own = state.moved && !fromRepo(address, ClaudeMarketplaceRepo)

	if state.moved && !state.own && pinned(ref) {
		state.own, state.pin = true, ref
	}
}

// pinned is whether ref keeps the plugin at a tag or a commit, which is the
// person's choice, and is not a branch the plugin is published on.
func pinned(ref string) bool { return ref != "" && ref != "main" && !strings.HasPrefix(ref, "pi-") }

// settle makes an installed plugin current by its marketplace as well.
func (state *pluginState) settle() {
	state.current = state.installed && (state.own || state.current && state.moved)
}

// copied is a plugin that the tool has a copy of and no other record: its own
// manifest alone tells where it is from.
func (state *pluginState) copied() {
	state.installed = true
	state.own = state.current && !fromRepo(state.repo, ClaudeMarketplaceRepo)
}

// marketplaceID reports whether id is another plugin of the hepos
// marketplace than p.
func (p *Plugin) marketplaceID(id string) bool {
	return id != p.ID() && strings.HasSuffix(id, "@"+ClaudeMarketplace)
}

// pluginRecord is a plugin in the installed_plugins.json of omp and Claude
// Code.
type pluginRecord struct {
	Scope   string `json:"scope"`
	Path    string `json:"installPath"`
	Version string `json:"version"`
}

// leaveMarketplace is the command of tool that removes the hepos marketplace.
func leaveMarketplace(tool string) func(*Plugin) PluginCommand {
	return func(*Plugin) PluginCommand {
		return command(tool, "plugin", "marketplace", "remove", ClaudeMarketplace)
	}
}

// addCopy records a source the tool loads the plugin from, to show: without the
// credentials an address can hold, and from the home directory.
func (p *Plugin) addCopy(state *pluginState, source string) {
	if address, err := url.Parse(source); err != nil {
		source = "another address"
	} else if address.User != nil {
		address.User = nil
		source = address.String()
	}

	if rest, ok := strings.CutPrefix(source, p.home+"/"); ok {
		source = "~/" + rest
	}

	state.copies = append(state.copies, source)
}

// ---------------------------------------------------------------- Claude Code

func readClaudePlugin(p *Plugin) (pluginState, error) {
	registration, err := ReadClaudeRegistration(p.source, p.home)
	if err != nil {
		return pluginState{}, err
	}

	state := pluginState{installed: slices.Contains(registration.Installed, p.ID()), marketplace: registration.Moved()}
	if registration.Own() {
		state.own, state.leave = true, true
		state.pin = cmp.Or(marketplacePin(registration.known), marketplacePin(registration.declared))
	}

	if !state.installed {
		return state, nil
	}

	state.current = registration.Marketplace && !registration.Former()
	state.mismatched = state.current && registration.Mismatched()

	dir, err := claudeConfigDir(p.source, p.home)
	if err != nil {
		return state, err
	}

	var plugins map[string][]pluginRecord
	if err = readRecords(filepath.Join(dir, "plugins", "installed_plugins.json"), &plugins, "plugins"); err != nil {
		return state, err
	}

	// The one hep installs is the user's; a project can have another.
	records := plugins[p.ID()]
	if i := max(
		0,
		slices.IndexFunc(records, func(r pluginRecord) bool { return r.Scope == ScopeUser }),
	); len(
		records,
	) > 0 {
		state.version = pluginVersion(records[i].Path, records[i].Version)
	}

	return state, nil
}

// updateClaudePlugin only updates: hep installs and moves Claude Code's plugin
// with its own code.
func updateClaudePlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	if !state.outdated {
		return nil
	}

	return []PluginCommand{
		command("claude", "plugin", "marketplace", "update", ClaudeMarketplace),
		command("claude", "plugin", "update", p.ID()),
	}
}

// ---------------------------------------------------------------- omp

// ompPluginRoot is where omp keeps the profile's marketplaces.json and
// plugins directory: its configuration root, or its directory below
// XDG_DATA_HOME once that exists (omp v19.8.14, packages/utils/src/dirs.ts).
func (p *Plugin) ompPluginRoot() (string, error) {
	agent, err := OMPAgentDir(p.source, p.home, p.detected.Profile)
	if err != nil {
		return "", err
	}

	root, data := ompRoot(p.source, p.home), filepath.Join(p.source.Get("XDG_DATA_HOME"), "omp")
	if p.detected.Profile != DefaultOMPProfile {
		root = filepath.Join(root, "profiles", p.detected.Profile)
		data = filepath.Join(data, "profiles", p.detected.Profile)
	}

	if agent != filepath.Join(root, "agent") || !filepath.IsAbs(data) {
		return root, nil
	}

	if _, err = os.Stat(data); errors.Is(err, fs.ErrNotExist) {
		return root, nil
	}

	return data, err
}

func readOMPPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	root, err := p.ompPluginRoot()
	if err != nil {
		return state, err
	}

	var marketplaces []struct {
		Name   string `json:"name"`
		Source string `json:"sourceUri"`
	}

	if err = readRecords(filepath.Join(root, "marketplaces.json"), &marketplaces, "marketplaces"); err != nil {
		return state, err
	}

	for _, marketplace := range marketplaces {
		if marketplace.Name == ClaudeMarketplace {
			state.addMarketplace(marketplace.Source, "")
		}
	}

	var plugins map[string][]pluginRecord

	installed := filepath.Join(root, "plugins", "installed_plugins.json")
	if err = readRecords(installed, &plugins, "plugins"); err != nil {
		return state, err
	}

	for id, records := range plugins {
		if len(records) == 0 {
			continue
		}

		state.shared = state.shared || p.marketplaceID(id)

		if id != p.ID() {
			continue
		}

		if !filepath.IsAbs(records[0].Path) {
			return state, errPluginFormat(installed)
		}

		state.installed = true

		if err = state.readManifest(filepath.Join(records[0].Path, "package.json")); err != nil {
			return state, err
		}

		state.version = pluginVersion(records[0].Path, records[0].Version)
	}

	state.settle()

	if state.installed {
		return state, nil
	}

	// `omp plugin link` records a local checkout here alone.
	link := pluginState{}

	manifest := filepath.Join(root, "plugins", "node_modules", p.ompPackage(), "package.json")
	if err = link.readManifest(manifest); err != nil {
		return state, err
	}

	if _, err = os.Stat(manifest); err == nil {
		state.version, state.installed, state.current, state.own = link.version, true, true, true
	}

	return state, nil
}

// ompPackage is the package name of omp's plugin.
func (p *Plugin) ompPackage() string { return "@hepos/" + p.name + "-omp" }

// omp is an `omp plugin` command in the plugin's profile. The default one has
// no flag, so a profile that hep inherited from omp is taken out.
func (p *Plugin) omp(args ...string) PluginCommand {
	if p.detected.Profile != DefaultOMPProfile {
		return command(append([]string{"omp", "--profile", p.detected.Profile, "plugin"}, args...)...)
	}

	names := []string{"OMP_PROFILE", "PI_PROFILE"}
	if dir, err := OMPAgentDir(p.source, p.home, DefaultOMPProfile); err == nil &&
		dir != filepath.Clean(p.source.Get("PI_CODING_AGENT_DIR")) {
		names = append(names, "PI_CODING_AGENT_DIR")
	}

	return PluginCommand{Args: append([]string{"omp", "plugin"}, args...), Env: p.unset(names...)}
}

func installOMPPlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	var commands []PluginCommand

	if state.moved {
		commands = append(commands, p.omp("marketplace", "update", ClaudeMarketplace))
	} else {
		if state.marketplace {
			commands = append(commands, p.omp("marketplace", "remove", ClaudeMarketplace))
		}

		commands = append(commands, p.omp("marketplace", "add", ClaudeMarketplaceRepo))
	}

	if state.installed {
		return append(commands, p.omp("upgrade", p.ID()))
	}

	return append(commands, p.omp("install", p.ID()))
}

func removeOMPPlugin(p *Plugin, _ pluginState) []PluginCommand {
	return []PluginCommand{p.omp("uninstall", p.ID())}
}

func leaveOMPMarketplace(p *Plugin) PluginCommand {
	return p.omp("marketplace", "remove", ClaudeMarketplace)
}

// ---------------------------------------------------------------- Codex

func readCodexPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	dir, err := codexHome(PlanInput{Source: p.source, Home: p.home})
	if err != nil {
		return state, err
	}

	path := filepath.Join(dir, "config.toml")

	content, _, _, err := readFile(path)
	if err != nil {
		return state, err
	}

	var marketplace struct {
		Source string `json:"source"`
		Ref    string `json:"ref"`
	}

	raw, found, err := edit.TOMLGetTable(content, "marketplaces", ClaudeMarketplace)
	if err != nil || found && sonic.ConfigStd.Unmarshal(raw, &marketplace) != nil {
		return state, errPluginFormat(path)
	}

	if found {
		state.addMarketplace(marketplace.Source, marketplace.Ref)
	}

	var plugins map[string]any

	raw, found, err = edit.TOMLGetTable(content, "plugins")
	if err != nil || found && sonic.ConfigStd.Unmarshal(raw, &plugins) != nil {
		return state, errPluginFormat(path)
	}

	for id := range plugins {
		state.shared = state.shared || p.marketplaceID(id)
	}

	if _, ok := plugins[p.ID()]; !ok {
		return state, nil
	}

	// Codex counts a plugin as installed only with its copy, kept by version.
	cache := filepath.Join(dir, "plugins", "cache", ClaudeMarketplace, p.name)

	versions, err := os.ReadDir(cache)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}

	if err != nil {
		return state, err
	}

	for _, version := range versions {
		state.installed = true
		copied, dir := pluginState{}, filepath.Join(cache, version.Name())

		if err = copied.readManifest(filepath.Join(dir, ".codex-plugin", "plugin.json")); err != nil {
			return state, err
		}

		copied.version = pluginVersion(dir, copied.version)

		if !state.current || copied.current && copied.newer(state) {
			state.version, state.current = copied.version, copied.current
		}
	}

	state.settle()

	return state, nil
}

func installCodexPlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	var commands []PluginCommand

	if !state.moved {
		if state.marketplace {
			commands = append(commands, command("codex", "plugin", "marketplace", "remove", ClaudeMarketplace))
		}

		commands = append(commands, command("codex", "plugin", "marketplace", "add", ClaudeMarketplaceRepo))
	}

	// It also reinstalls the marketplace's installed plugins, and refuses a
	// local marketplace.
	if state.moved && !state.own || state.installed {
		commands = append(commands, command("codex", "plugin", "marketplace", "upgrade", ClaudeMarketplace))
	}

	if !state.installed {
		commands = append(commands, command("codex", "plugin", "add", p.ID()))
	}

	return commands
}

func removeCodexPlugin(p *Plugin, _ pluginState) []PluginCommand {
	return []PluginCommand{command("codex", "plugin", "remove", p.ID())}
}

// ---------------------------------------------------------------- Copilot CLI

func readCopilotPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	dir, err := copilotDir(p.source, p.home)
	if err != nil {
		return state, err
	}

	var marketplace map[string]any

	settings := filepath.Join(dir, "settings.json")

	found, err := readMember(settings, &marketplace, claudeMarketplacePath...)
	if err != nil {
		return state, err
	}

	if found {
		source := marketplaceSource(marketplace)
		ref, _ := source["ref"].(string) //nolint:errcheck // Without one it is "".
		state.addMarketplace(marketplaceRepo(source), ref)
	}

	// Copilot CLI has no such member before the first plugin.
	var plugins []struct {
		Name        string `json:"name"`
		Marketplace string `json:"marketplace"`
		Version     string `json:"version"`
	}

	if _, err = readMember(filepath.Join(dir, "config.json"), &plugins, "installedPlugins"); err != nil {
		return state, err
	}

	direct := false

	for _, plugin := range plugins {
		id := plugin.Name + "@" + plugin.Marketplace
		state.shared = state.shared || p.marketplaceID(id)
		state.installed = state.installed || id == p.ID()

		// Installed by address or path, from no marketplace.
		if plugin.Marketplace == "" && plugin.Name == p.name {
			direct, state.version = true, plugin.Version
		}
	}

	// The plugins of a local directory are loaded from there and only enabled.
	if source := marketplaceSource(marketplace); !state.installed && source["source"] == "directory" {
		var enabled map[string]any
		if _, err = readMember(settings, &enabled, "enabledPlugins"); err != nil {
			return state, err
		}

		if enabled[p.ID()] == true {
			state.installed, state.current = true, true

			return state, nil
		}
	}

	if state.installed && direct {
		state.copies = []string{p.ID(), "a plugin " + p.name + " installed without a marketplace"}
	}

	if !state.installed && direct {
		state.installed, state.current, state.own = true, true, true

		return state, nil
	}

	if !state.installed {
		return state, nil
	}

	err = state.readManifest(filepath.Join(dir, "installed-plugins", ClaudeMarketplace, p.name, "plugin.json"))
	state.settle()

	return state, err
}

// movesCopilot is whether Install changes the marketplace's address in Copilot
// CLI's settings.
func (p *Plugin) movesCopilot(state pluginState) bool {
	return p.detected.ID == "copilot" && state.marketplace && !state.moved
}

// copilotMove changes the marketplace's address in Copilot CLI's
// settings. Its own commands add no second hepos marketplace, and remove the
// first one only together with its plugins.
func (p *Plugin) copilotMove() (*Change, error) {
	dir, err := copilotDir(p.source, p.home)
	if err != nil {
		return nil, err
	}

	path := filepath.Join(dir, "settings.json")

	before, _, mode, err := readFile(path)
	if err != nil {
		return nil, err
	}

	source, err := marshal(map[string]any{"source": "github", "repo": ClaudeMarketplaceRepo})
	if err != nil {
		return nil, err
	}

	value := ValueRecord{Kind: KindJSON, Path: append(slices.Clone(claudeMarketplacePath), "source")}

	after, err := edit.JSONSet(before, source, value.Path...)
	if err != nil {
		return nil, err
	}

	return &Change{
		Path: path, Before: before, After: after, Mode: mode, Existed: true, values: []ValueRecord{value},
	}, nil
}

func (p *Plugin) moveCopilotMarketplace() error {
	change, err := p.copilotMove()
	if err != nil {
		return err
	}

	return editSettings(change.Path, func(now []byte) ([]byte, error) {
		if !bytes.Equal(now, change.Before) {
			return nil, errStale
		}

		return change.After, p.backUp(change.Path, now)
	})
}

func installCopilotPlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	var commands []PluginCommand

	if !state.marketplace {
		commands = append(commands, command("copilot", "plugin", "marketplace", "add", ClaudeMarketplaceRepo))
	}

	if state.installed {
		return append(commands, command("copilot", "plugin", "update", p.ID()))
	}

	return append(commands, command("copilot", "plugin", "install", p.ID()))
}

func removeCopilotPlugin(p *Plugin, _ pluginState) []PluginCommand {
	return []PluginCommand{command("copilot", "plugin", "uninstall", p.ID())}
}

// ---------------------------------------------------------------- OpenCode

// openCodeFiles are OpenCode's global configuration files. It reads both.
func (p *Plugin) openCodeFiles() ([]string, error) {
	dir, err := openCodeConfigDir(PlanInput{Source: p.source, Home: p.home})

	return []string{filepath.Join(dir, "opencode.json"), filepath.Join(dir, "opencode.jsonc")}, err
}

func readOpenCodePlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	files, err := p.openCodeFiles()
	if err != nil {
		return state, err
	}

	for _, file := range files {
		targets, err := packageEntries(file, "plugins", "package")
		if err != nil {
			return state, err
		}

		for _, target := range targets {
			repo, path, _ := strings.Cut(strings.TrimPrefix(target, "github:"), "#")
			if path == "" {
				path = target
			}

			if strings.HasSuffix(strings.ReplaceAll(path, ":", "/"), "/opencode/"+p.name) {
				ref, _, _ := strings.Cut(path, "::")
				if !strings.Contains(target, "#") {
					ref = ""
				}

				p.addEntry(&state, repo, ref, target)
			}
		}
	}

	if len(state.entries) > 0 {
		state.version, err = p.openCodeVersion(state.entries[0])
	}

	return state, err
}

// openCodeVersion is the version of the plugin OpenCode installed last for
// target, in its cache: npm/git-<repository>-<hash of target>/<time>/ (OpenCode
// 2.5.1).
func (p *Plugin) openCodeVersion(target string) (string, error) {
	cache := p.source.Get("XDG_CACHE_HOME")
	if !filepath.IsAbs(cache) {
		cache = filepath.Join(p.home, ".cache")
	}

	sum := sha256.Sum256([]byte(target))
	dir := filepath.Join(cache, "opencode", "npm",
		"git-"+filepath.Base(ClaudeMarketplaceRepo)+"-"+hex.EncodeToString(sum[:6]))

	installs, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(installs) == 0 {
		return "", nil
	}

	if err != nil {
		return "", err
	}

	last := slices.MaxFunc(installs, func(a, b fs.DirEntry) int {
		return cmp.Or(cmp.Compare(len(a.Name()), len(b.Name())), strings.Compare(a.Name(), b.Name()))
	})

	copied := pluginState{}
	err = copied.readManifest(
		filepath.Join(dir, last.Name(), "node_modules", "@hepos", p.name+"-opencode", "package.json"),
	)

	return copied.version, err
}

// openCodeTries is how often hep asks OpenCode to update the plugin, a second
// apart, and openCodeNotLoaded what it says before it has loaded the plugin.
const (
	openCodeTries     = 10
	openCodeNotLoaded = "Plugin is not configured"
)

// updateOpenCode asks OpenCode until the update is there. Its background service
// does it, and does not know the plugin until it has loaded it, some time after it
// started for the first command. It then also updates by itself, and says that
// there is nothing to update while that runs.
func (p *Plugin) updateOpenCode(ctx context.Context, run func(PluginCommand) error) error {
	again := time.NewTicker(time.Second)
	defer again.Stop()

	for try := 1; ; try++ {
		state, err := p.read()
		if err != nil {
			return err
		}

		err = p.run(installOpenCodePlugin(p, state, ""), run)
		if failed, ok := errors.AsType[*CommandError](err); try == openCodeTries ||
			err != nil && (!ok || !strings.Contains(failed.Output, openCodeNotLoaded)) {
			return err
		}

		if state, readErr := p.read(); err == nil && (readErr != nil || p.behind(state) == "") {
			return nil
		}

		select {
		case <-ctx.Done():
			return err
		case <-again.C:
		}
	}
}

// packageEntries are the packages listed in the member key of the JSON file
// at path: strings, or objects that name theirs in field.
func packageEntries(path, key, field string) ([]string, error) {
	var list []any
	if _, err := readMember(path, &list, key); err != nil {
		return nil, err
	}

	var packages []string

	for _, entry := range list {
		if object, ok := entry.(map[string]any); ok {
			entry = object[field]
		}

		if name, ok := entry.(string); ok {
			packages = append(packages, name)
		}
	}

	return packages, nil
}

// addEntry adds the plugin's package entry, configured from repo at ref, to state.
func (p *Plugin) addEntry(state *pluginState, repo, ref, entry string) {
	switch {
	case fromRepo(repo, claudeFormerRepo):
		state.former = append(state.former, entry)
	case fromRepo(repo, ClaudeMarketplaceRepo) && pinned(ref):
		state.own, state.pin = true, ref
	case fromRepo(repo, ClaudeMarketplaceRepo):
		state.entries = append(state.entries, entry)
	default:
		state.own = true
	}

	if !fromRepo(repo, claudeFormerRepo) {
		p.addCopy(state, entry)
	}

	state.installed = true
	state.current = len(state.former) == 0
}

func installOpenCodePlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	var commands []PluginCommand

	if len(state.entries) == 0 && !state.own {
		commands = append(commands, command("opencode", "plugin", "add",
			"github:"+ClaudeMarketplaceRepo+"#main::path:opencode/"+p.name))
	}

	if state.outdated {
		for _, target := range state.entries {
			commands = append(commands, command("opencode", "plugin", "update", target))
		}
	}

	for _, target := range state.former {
		commands = append(commands, command("opencode", "plugin", "remove", target))
	}

	return commands
}

func removeOpenCodePlugin(_ *Plugin, state pluginState) []PluginCommand {
	targets := slices.Concat(state.entries, state.former)
	commands := make([]PluginCommand, len(targets))

	for i, target := range targets {
		commands[i] = command("opencode", "plugin", "remove", target)
	}

	return commands
}

// keepLink returns what undoes OpenCode's replacing path, when that is a
// link, by a plain file: the linked file gets the new content, and path is
// the link again.
func (p *Plugin) keepLink(path string) (restore func() error, err error) {
	link, err := os.Readlink(path)
	if err != nil {
		return func() error { return nil }, nil //nolint:nilerr // Not a link: nothing to keep.
	}

	target, err := resolve(path)
	if err != nil {
		return nil, err
	}

	before, _, mode, err := readFile(target)
	if err != nil {
		return nil, err
	}

	return func() error {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return err
		}

		after, _, _, err := readFile(path)
		if err != nil {
			return err
		}

		if !bytes.Equal(after, before) {
			if err = p.backUp(target, before); err != nil {
				return err
			}

			if err = writeFile(target, after, mode, func() error {
				now, _, _, err := readFile(target)
				if err == nil && !bytes.Equal(now, before) {
					err = errors.New(
						target + " changed meanwhile; " + p.detected.Name + "'s new settings are in " + path,
					)
				}

				return err
			}); err != nil {
				return err
			}
		}

		temp := path + ".hep-link"
		if err = removeFile(temp); err != nil {
			return err
		}

		if err = os.Symlink(link, temp); err != nil {
			return err
		}

		return os.Rename(temp, path)
	}, nil
}

// ---------------------------------------------------------------- Pi

func readPiPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	dir, err := piAgentDir(PlanInput{Source: p.source, Home: p.home})
	if err != nil {
		return state, err
	}

	packages, err := packageEntries(filepath.Join(dir, "settings.json"), "packages", "source")
	if err != nil {
		return state, err
	}

	for _, entry := range packages {
		repo, ref, copied := piPackage(p.home, dir, entry)

		// A repository of hepos is one package in Pi, so its ref tells the
		// environment: a branch, or a pin on it.
		env := p.piEnv(ref, copied)

		ours := env == p.env
		if !fromRepo(repo, ClaudeMarketplaceRepo) && !fromRepo(repo, claudeFormerRepo) {
			ours = p.piCopy(copied)
		}

		if !ours {
			if fromRepo(repo, ClaudeMarketplaceRepo) {
				state.replaces = "its hepos plugin for " + env
			}

			continue
		}

		p.addEntry(&state, repo, ref, repo)

		manifest := pluginState{}
		if err = manifest.readManifest(filepath.Join(copied, "package.json")); err != nil {
			return state, err
		}

		// Prod's package is the whole repository, whose root loads this one.
		state.version = pluginVersion(filepath.Join(copied, "pi", p.name), manifest.version)
	}

	return state, nil
}

// piEnv is the environment whose plugin Pi has from a repository of hepos at
// ref, copied to a directory.
func (p *Plugin) piEnv(ref, copied string) string {
	if env, ok := strings.CutPrefix(ref, "pi-"); ok {
		return env
	}

	// Prod's until the package of a pin says otherwise.
	if pinned(ref) && p.env != DefaultEnv && p.piCopy(copied) {
		return p.env
	}

	return DefaultEnv
}

// piPackage splits a package in the settings in Pi's directory dir into what
// `pi remove` takes and its git ref, and finds its copy ("" for npm's): Pi
// clones a repository into git/<host>/<path>, and uses a local path, which it
// keeps relative to dir, in place.
func piPackage(home, dir, entry string) (address, ref, copied string) {
	if strings.HasPrefix(entry, "npm:") {
		return entry, "", ""
	}

	if !strings.HasPrefix(entry, "git:") && !strings.HasPrefix(entry, "git@") && !strings.Contains(entry, "://") {
		if rest, ok := strings.CutPrefix(entry, "~/"); ok {
			entry = filepath.Join(home, rest)
		} else if !filepath.IsAbs(entry) {
			entry = filepath.Join(dir, entry)
		}

		return entry, "", entry
	}

	address = entry
	if i := strings.LastIndexByte(entry, '@'); i > strings.LastIndexByte(entry, '/') {
		address, ref = entry[:i], entry[i+1:]
	}

	path := strings.TrimPrefix(address, "git:")
	if _, rest, ok := strings.Cut(path, "://"); ok {
		path = rest
	}

	// Without the user of the host (git@, or credentials).
	if user, rest, ok := strings.Cut(path, "@"); ok && !strings.Contains(user, "/") {
		path = rest
	}

	path = strings.Replace(path, ":", "/", 1)

	return address, ref, filepath.Join(dir, "git", strings.TrimSuffix(path, ".git"))
}

// piCopy reports whether the package at dir is the plugin. Pi loads none
// without a readable package.json.
func (p *Plugin) piCopy(dir string) bool {
	var name string

	found, err := readMember(filepath.Join(dir, "package.json"), &name, "name")

	return err == nil && found && dir != "" && name == "@hepos/"+p.name+"-pi"
}

// pi is a `pi` command on Pi's own directory: omp points Pi at the directory
// of the omp profile it runs.
func (p *Plugin) pi(args ...string) PluginCommand {
	var names []string

	if p.source.Get("OMP_PROFILE") != "" || p.source.Get("OMP_BASH_SESSION") != "" {
		names = []string{"PI_PROFILE", "PI_SESSION_FILE", "PI_SESSION_ID"}
	}

	if dir, err := piAgentDir(PlanInput{Source: p.source, Home: p.home}); err == nil &&
		dir != filepath.Clean(p.source.Get("PI_CODING_AGENT_DIR")) {
		names = append(names, "PI_CODING_AGENT_DIR")
	}

	return PluginCommand{Args: append([]string{"pi"}, args...), Env: p.unset(names...)}
}

const piGit = "git:github.com/"

// installPi runs install's commands for Pi, on a clean start: Pi takes what is
// where it clones the repository for a finished clone, though git was killed
// halfway, and then fails each time or installs an empty plugin.
func (p *Plugin) installPi(state pluginState, run func(PluginCommand) error) error {
	dir, err := p.source.Dir()
	if err != nil {
		return err
	}

	// Another hep's Pi can be cloning right now.
	file, err := lockNamed(dir, "pi-plugin.lock", "installing the hepos plugin in Pi", lockWait)
	if err != nil {
		return err
	}
	defer unlock(file)

	left, err := p.clearPiClone()
	if err != nil {
		return err
	}

	err = p.run(installPiPlugin(p, state, ""), run)
	if err != nil && left != "" {
		err = exit.With(exit.CodeOf(err), fmt.Errorf("%w; if it fails again, delete %s first", err, left))
	}

	return err
}

// clearPiClone removes the clone of ClaudeMarketplaceRepo that a killed git left
// in Pi's directory: no package of the settings uses it, and git, which writes
// the index last, has written none. left is what else is there unused.
func (p *Plugin) clearPiClone() (left string, err error) {
	dir, err := piAgentDir(PlanInput{Source: p.source, Home: p.home})
	if err != nil {
		return "", err
	}

	packages, err := packageEntries(filepath.Join(dir, "settings.json"), "packages", "source")
	if err != nil {
		return "", err
	}

	for _, entry := range packages {
		if repo, _, _ := piPackage(p.home, dir, entry); fromRepo(repo, ClaudeMarketplaceRepo) {
			return "", nil
		}
	}

	linked, clone := false, dir

	for _, name := range strings.Split("git/github.com/"+ClaudeMarketplaceRepo, "/") {
		clone = filepath.Join(clone, name)

		info, err := os.Lstat(clone)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}

		if err != nil {
			return "", err
		}

		linked = linked || !info.IsDir()
	}

	cut, err := cutClone(clone)
	if err != nil || !cut {
		return clone, err
	}

	if linked {
		return "", exit.New(exit.Blocked, "Pi has an unfinished copy of the hepos plugin in "+clone+
			", which hep leaves because the path has a link; delete that folder")
	}

	return "", os.RemoveAll(clone)
}

// cutClone is whether dir is empty or a clone that git did not finish.
func cutClone(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return err == nil, err
	}

	git := filepath.Join(dir, ".git")
	if info, err := os.Lstat(git); err != nil || !info.IsDir() {
		return false, nil //nolint:nilerr // Not a clone.
	}

	_, err = os.Lstat(filepath.Join(git, "index"))

	return errors.Is(err, fs.ErrNotExist), nil
}

func installPiPlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	var commands []PluginCommand

	if len(state.entries) == 0 && !state.own {
		address := piGit + ClaudeMarketplaceRepo
		if p.ref != "" {
			address += "@" + p.ref
		}

		commands = append(commands, p.pi("install", address))
	}

	if state.outdated {
		for _, address := range state.entries {
			commands = append(commands, p.pi("update", address))
		}
	}

	for _, address := range state.former {
		commands = append(commands, p.pi("remove", address))
	}

	return commands
}

func removePiPlugin(p *Plugin, state pluginState) []PluginCommand {
	packages := slices.Concat(state.entries, state.former)
	commands := make([]PluginCommand, len(packages))

	for i, address := range packages {
		commands[i] = p.pi("remove", address)
	}

	return commands
}

// ---------------------------------------------------------------- Antigravity

func readAntigravityPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	path := filepath.Join(p.home, ".gemini", "config", "plugins", p.name, "plugin.json")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}

	err := state.readManifest(path)
	state.copied()

	return state, err
}

func installAntigravityPlugin(p *Plugin, _ pluginState, _ string) []PluginCommand {
	return []PluginCommand{command("agy", "plugin", "install", pluginRepoURL+"/tree/main/antigravity/"+p.name)}
}

func removeAntigravityPlugin(p *Plugin, _ pluginState) []PluginCommand {
	return []PluginCommand{command("agy", "plugin", "uninstall", p.name)}
}

// ---------------------------------------------------------------- Kiro

func readKiroPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	dir, err := dirVar(p.source, "KIRO_HOME")
	if err != nil {
		return state, err
	}

	if dir == "" {
		dir = filepath.Join(p.home, ".kiro")
	}

	dir = filepath.Join(dir, "powers")

	var powers []struct {
		Name string `json:"name"`
	}

	if err = readRecords(filepath.Join(dir, "installed.json"), &powers, "installedPowers"); err != nil {
		return state, err
	}

	for _, power := range powers {
		state.installed = state.installed || power.Name == p.name
	}

	if !state.installed {
		return state, nil
	}

	err = state.readManifest(filepath.Join(dir, "installed", p.name, "plugin.json"))
	state.copied()

	return state, err
}

// installKiroPlugin installs from a clone: Kiro CLI takes no address. It
// copies the power, so the clone can go.
func installKiroPlugin(p *Plugin, _ pluginState, clone string) []PluginCommand {
	return []PluginCommand{
		{
			Args: []string{"git", "clone", "--quiet", "--depth", "1", pluginRepoURL, clone},
			Env:  map[string]string{"GIT_TERMINAL_PROMPT": "0"},
		},
		command("kiro-cli", "powers", "install", filepath.Join(clone, "kiro", p.name)),
	}
}

func removeKiroPlugin(p *Plugin, _ pluginState) []PluginCommand {
	return []PluginCommand{command("kiro-cli", "powers", "uninstall", p.name)}
}

// ---------------------------------------------------------------- Grok Build

// grokInstall is an entry of Grok's registry.json: a repository, a directory, or
// a plugin of a marketplace, which Grok copies from its own clone.
type grokInstall struct {
	Kind struct {
		URL    string `json:"url"`
		Ref    string `json:"git_ref"`
		Subdir string `json:"subdir"`
	} `json:"kind"`
	Marketplace *struct {
		Source string `json:"source_url_or_path"`
		Subdir string `json:"plugin_subdir"`
	} `json:"marketplace"`
	Path    string `json:"path"`
	Plugins map[string]struct {
		Version string `json:"version"`
		Subdir  string `json:"subdir"`
	} `json:"plugins"`
}

func readGrokPlugin(p *Plugin) (pluginState, error) {
	var state pluginState

	dir, err := grokHome(p.source, p.home)
	if err != nil {
		return state, err
	}

	var installs map[string]grokInstall
	if err = readRecords(filepath.Join(dir, "installed-plugins", "registry.json"), &installs, "repos"); err != nil {
		return state, err
	}

	for _, key := range slices.Sorted(maps.Keys(installs)) {
		install := installs[key]

		plugin, ok := install.Plugins[p.name]
		if !ok {
			continue
		}

		address, subdir := install.Kind.URL, install.Kind.Subdir
		if install.Marketplace != nil {
			address, subdir = install.Marketplace.Source, install.Marketplace.Subdir
		}

		// Of two by one name, Grok loads the first.
		if !state.installed {
			state.version = pluginVersion(filepath.Join(install.Path, plugin.Subdir), plugin.Version)
		}

		state.installed = true

		// The repository itself is hep's plugin for Grok too. Any other directory
		// has another tool's.
		switch {
		case fromRepo(address, claudeFormerRepo),
			fromRepo(address, ClaudeMarketplaceRepo) && subdir != "" && subdir != "grok/"+p.name:
			state.former = append(state.former, p.name)
		case fromRepo(address, ClaudeMarketplaceRepo) && install.Kind.Ref != "":
			// Grok updates none that is installed at a ref, not even a branch.
			state.own, state.pin = true, install.Kind.Ref
		case fromRepo(address, ClaudeMarketplaceRepo):
			state.entries = append(state.entries, p.name)
		default:
			state.own = true
		}
	}

	// Grok takes plugins by name alone, so none goes while one is the person's.
	if state.own {
		state.former, state.entries = nil, nil
	}

	state.current = state.installed && len(state.former) == 0

	path := filepath.Join(dir, "config.toml")

	content, _, _, err := readFile(path)
	if err != nil {
		return state, err
	}

	var off []string

	raw, found, err := edit.TOMLGetTable(content, grokPlugins, grokDisabled)
	if err != nil || found && sonic.ConfigStd.Unmarshal(raw, &off) != nil {
		return state, errPluginFormat(path)
	}

	state.disabled = slices.Contains(off, p.name)

	return state, nil
}

// installGrokPlugin installs from the repository, not from a marketplace:
// Grok shares Claude Code's marketplaces, and its `plugin marketplace remove`
// takes hepos out of Claude Code, which then loads the plugin no more. So hep
// never runs that.
func installGrokPlugin(p *Plugin, state pluginState, _ string) []PluginCommand {
	if state.outdated {
		return []PluginCommand{command("grok", "plugin", "update", p.name)}
	}

	commands := removeGrokPlugin(p, state)

	commands = append(commands, command("grok", "plugin", "install", ClaudeMarketplaceRepo+"#grok/"+p.name, "--trust"))
	if state.disabled && !state.installed {
		commands = append(commands, command("grok", "plugin", "enable", p.name))
	}

	return commands
}

// removeGrokPlugin removes one of the plugin's installs per command.
func removeGrokPlugin(_ *Plugin, state pluginState) []PluginCommand {
	names := slices.Concat(state.entries, state.former)
	commands := make([]PluginCommand, len(names))

	for i, name := range names {
		commands[i] = command("grok", "plugin", "uninstall", name, "--confirm")
	}

	return commands
}

// The lists of plugins in Grok's config.toml: `plugin install` adds to the
// enabled ones, and `plugin enable` moves one there from the disabled ones.
const (
	grokPlugins  = "plugins"
	grokEnabled  = "enabled"
	grokDisabled = "disabled"
)

// grokFile reads Grok's config.toml.
func (p *Plugin) grokFile() (path string, content []byte, mode fs.FileMode, err error) {
	dir, err := grokHome(p.source, p.home)
	if err != nil {
		return "", nil, 0, err
	}

	path = filepath.Join(dir, "config.toml")
	content, _, mode, err = readFile(path)

	return path, content, mode, err
}

// keepGrokText returns what puts the person's text back into config.toml: Grok
// writes the whole file anew to change its lists of plugins, and drops the
// comments. Where hep cannot make the same change to the text, what Grok wrote
// stays.
func (p *Plugin) keepGrokText() (restore func() error, err error) {
	path, before, _, err := p.grokFile()
	if err != nil {
		return nil, err
	}

	return func() error {
		return editSettings(path, func(now []byte) ([]byte, error) {
			if kept, ok := withGrokLists(before, now); ok {
				return kept, nil
			}

			return now, nil
		})
	}, nil
}

// withGrokLists is text with the lists of plugins of now; false when that is not
// all that differs.
func withGrokLists(text, now []byte) ([]byte, bool) {
	if len(bytes.TrimSpace(text)) == 0 {
		return nil, false
	}

	for _, key := range []string{grokEnabled, grokDisabled} {
		had, err := grokList(text, key)
		if err != nil {
			return nil, false
		}

		has, err := grokList(now, key)
		if err != nil {
			return nil, false
		}

		for _, name := range has {
			if text, err = edit.TOMLStringAdd(text, name, key, grokPlugins); err != nil {
				return nil, false
			}
		}

		for _, name := range had {
			if slices.Contains(has, name) {
				continue
			}

			if text, err = edit.TOMLStringRemove(text, name, key, grokPlugins); err != nil {
				return nil, false
			}
		}
	}

	return text, sameGrokConfig(text, now)
}

func grokList(content []byte, key string) ([]string, error) {
	var names []string

	raw, found, err := edit.TOMLGetTable(content, grokPlugins, key)
	if err == nil && found {
		err = sonic.ConfigStd.Unmarshal(raw, &names)
	}

	return names, err
}

// sameGrokConfig reports whether a and b say the same to Grok, to which an empty
// list of plugins is none.
func sameGrokConfig(a, b []byte) bool {
	var configs [2]map[string]any

	for i, content := range [][]byte{a, b} {
		if toml.Unmarshal(content, &configs[i]) != nil {
			return false
		}

		plugins, ok := configs[i][grokPlugins].(map[string]any)
		if !ok {
			continue
		}

		maps.DeleteFunc(plugins, func(key string, value any) bool {
			names, ok := value.([]any)

			return ok && len(names) == 0 && (key == grokEnabled || key == grokDisabled)
		})

		if len(plugins) == 0 {
			delete(configs[i], grokPlugins)
		}
	}

	return reflect.DeepEqual(configs[0], configs[1])
}

// forgetGrok takes the plugin's name out of the enabled ones, where Grok leaves
// it, and the file with it when that was all.
func (p *Plugin) forgetGrok() error {
	path, before, _, err := p.grokFile()
	if err != nil {
		return err
	}

	after := p.withoutGrokName(before)
	if bytes.Equal(after, before) {
		return nil
	}

	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && len(bytes.TrimSpace(after)) == 0 {
		// One that changed meanwhile is edited as it is now.
		if err = removeUnchanged(path, before); !errors.Is(err, errStale) {
			return err
		}
	}

	return editSettings(path, func(now []byte) ([]byte, error) { return p.withoutGrokName(now), nil })
}

// withoutGrokName is content as it is where hep cannot edit it: the name of a
// plugin that is gone does nothing.
func (p *Plugin) withoutGrokName(content []byte) []byte {
	if after, err := edit.TOMLStringRemove(content, p.name, grokEnabled, grokPlugins); err == nil {
		return after
	}

	return content
}
