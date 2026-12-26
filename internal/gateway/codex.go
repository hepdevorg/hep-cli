package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

const (
	codexConfigFile    = "config.toml"
	codexProfileSuffix = ".config.toml"
	codexProviderKey   = "model_provider"
	codexModelKey      = "model"
	codexWebSearchKey  = "web_search"
	codexWebSearchOff  = "disabled"
	codexDevicePath    = "/oauth/device_authorization"
)

// codexDeviceURL is the first Codex with
// gateway_oauth.device_authorization_url; an older one refuses the whole
// configuration with it.
var codexDeviceURL = Version{0, 169, 0}

// CodexHasDeviceSignIn reports whether Codex at version can sign in to a
// gateway with a link and a code.
func CodexHasDeviceSignIn(version Version) bool { return !version.Less(codexDeviceURL) }

// CodexDeviceGrant asks the issuer whether Codex's client may sign in with a
// device code. Codex configured for one without the grant exits at startup
// over SSH instead of falling back to the browser. The request names a scope
// the issuer refuses, so it never starts a sign-in: only a client with the
// grant gets as far as invalid_scope.
func (s *Service) CodexDeviceGrant(ctx context.Context, profile Profile) (bool, error) {
	body, status, err := s.postForm(ctx, profile.Issuer+codexDevicePath, url.Values{
		"client_id": {CodexClient}, "resource": {GatewayResource}, "scope": {"none"},
	})
	if err != nil {
		return false, err
	}

	switch code := oauthError(body); {
	case status == http.StatusBadRequest && code == "invalid_scope":
		return true, nil
	case status == http.StatusBadRequest && code == "unauthorized_client":
		return false, nil
	default:
		return false, issuerError("check Codex's device sign-in", status, code)
	}
}

// CodexCatalog is a list of the models Codex can use, and whose list it is.
type CodexCatalog struct {
	// Workspace names the workspace as a sentence does ("hep's workspace X").
	Workspace string
	// Models are in the gateway's order; empty when the list was not read.
	Models []string
	// Shared is whether Codex uses that workspace too. A Codex that signs in
	// itself may be in another one, which hep cannot see.
	Shared bool
}

// FetchCodexModels lists the model IDs of the catalog Codex at version reads
// from the gateway, in its order: without a `model`, Codex starts on the
// first.
func FetchCodexModels(
	ctx context.Context,
	client *http.Client,
	profile Profile,
	token []byte,
	version Version,
) ([]string, error) {
	body, err := fetchListing(ctx, client, profile, token, "codex",
		"/codex/models?client_version="+version.String())
	if err != nil {
		return nil, err
	}

	var catalog struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}

	if err = sonic.Unmarshal(body, &catalog); err != nil {
		return nil, fmt.Errorf("list Codex's models at %s: invalid response", profile.Gateway)
	}

	ids := make([]string, 0, len(catalog.Models))

	for _, model := range catalog.Models {
		if validModelID.MatchString(model.Slug) {
			ids = append(ids, model.Slug)
		}
	}

	if len(ids) == 0 {
		return nil, errors.New(profile.Gateway + " lists no models for Codex")
	}

	return ids, nil
}

// codexModelValue reports the model hep starts its own Codex profile on.
func codexModelValue(value ValueRecord) bool {
	return value.Yields && value.Kind == KindTOMLKey && slices.Equal(value.Path, []string{codexModelKey})
}

// codexConfigs are the configuration files in Codex's home: config.toml,
// provider's profile, then every other profile (<name>.config.toml) by name.
// A file with several names (symlinks) is listed under the first only: two
// plans for one file would undo each other.
func codexConfigs(home, provider string) ([]string, error) {
	entries, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	names := []string{codexConfigFile, provider + codexProfileSuffix}

	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), codexProfileSuffix) {
			names = append(names, entry.Name())
		}
	}

	files := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))

	for _, name := range names {
		file := filepath.Join(home, name)

		target, err := resolve(file)
		if err != nil || seen[target] {
			continue // A dangling symlink: Codex reads nothing there.
		}

		seen[target] = true

		files = append(files, file)
	}

	return files, nil
}

// codexProfileFile is hep's profile in Codex's home, or config.toml when the
// profile is another name of it.
func codexProfileFile(home, provider string) string {
	config, profile := filepath.Join(home, codexConfigFile), filepath.Join(home, provider+codexProfileSuffix)
	if resolvedOrClean(profile) == resolvedOrClean(config) {
		return config
	}

	return profile
}

// codexText is the top-level string key of a Codex configuration; "" also
// when content is not TOML, which Codex cannot use either.
func codexText(content []byte, key string) string {
	raw, found, err := edit.TOMLGetKey(content, key)
	if err != nil || !found {
		return ""
	}

	var text string
	if sonic.Unmarshal(raw, &text) != nil {
		return ""
	}

	return text
}

// codexContent reads a Codex configuration file; nil when it is missing or
// unreadable.
func codexContent(path string) []byte {
	content, _, _, err := readFile(path)
	if err != nil {
		return nil
	}

	return content
}

// codexRecorded is the value of the top-level key that an install's records
// manage in file, if any.
func codexRecorded(previous *Install, file, key string) (ValueRecord, bool) {
	record, _, err := previousRecord(previous, file)
	if err != nil || record == nil {
		return ValueRecord{}, false
	}

	i := slices.IndexFunc(record.Values, func(v ValueRecord) bool {
		return v.Kind == KindTOMLKey && v.Path[0] == key
	})
	if i < 0 {
		return ValueRecord{}, false
	}

	return record.Values[i], true
}

// codexPersonal is codexText of file without hep: a value the previous
// install wrote counts as what it replaced.
func codexPersonal(previous *Install, file, key string) string {
	content := codexContent(file)

	if value, ok := codexRecorded(previous, file, key); ok {
		restored, err := restoreValue(file, value, content, false, &conflicts{})
		if err != nil {
			return ""
		}

		content = restored
	}

	return codexText(content, key)
}

// codexSelecting lists the files in Codex's home that select provider though
// hep did not write it there: Codex's own menus save it as the default, in
// config.toml or in the profile it runs.
func codexSelecting(previous *Install, home, provider string) ([]string, error) {
	files, err := codexConfigs(home, provider)
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(files, func(file string) bool {
		return codexPersonal(previous, file, codexProviderKey) != provider
	}), nil
}

// readCodex completes in with what Codex's configuration says without hep,
// saying which files get the settings they lack.
func readCodex(previous *Install, in *PlanInput) error {
	home, err := codexHome(*in)
	if err != nil {
		return err
	}

	in.CodexModel = codexPersonal(previous, filepath.Join(home, codexConfigFile), codexModelKey)

	if in.CodexSelecting, err = codexSelecting(previous, home, in.Profile.Provider); err != nil {
		return err
	}

	for _, file := range in.CodexSelecting {
		if codexText(codexContent(file), codexWebSearchKey) != codexWebSearchOff {
			in.warn("Codex itself made " + in.Profile.Display + " its provider in " + file + ", with its web " +
				"search on, which hepos refuses on some models and plans; hep turns that off there")
		}
	}

	return nil
}

// webSearchOffElsewhere reports whether it turns off web search in a file
// where another environment's install did: both need the same value there, so
// neither has to go first. Uninstalling that one brings web search back, which
// status then reports for this one.
func webSearchOffElsewhere(manifest *Manifest, key string, it Item) bool {
	if it.Kind != KindTOMLKey || it.Path[0] != codexWebSearchKey ||
		codexText(codexContent(it.File), codexWebSearchKey) != codexWebSearchOff {
		return false
	}

	for other, install := range manifest.Installs {
		if other == key || install.Product != ProductGateway || install.Harness != "codex" {
			continue
		}

		if _, ok := codexRecorded(install, it.File, codexWebSearchKey); ok {
			return true
		}
	}

	return false
}

// finishCodex completes out, an install over previous: a Codex home it leaves
// keeps no selection of the provider it takes from there. It returns what to
// say about hepos as Codex's default and the models Codex starts on.
func finishCodex(in PlanInput, previous *Install, out *planned) ([]string, error) {
	home, err := codexHome(in)
	if err != nil {
		return nil, err
	}

	if leavesCodexHome(previous, home, in.Profile.Provider) {
		if err = releaseCodexProvider(previous, in.Profile.Provider, out); err != nil {
			return nil, err
		}
	}

	var notes []string

	if codexProfileIsDefault(in, home) {
		notes = append(notes, filepath.Join(home, in.Profile.Provider+codexProfileSuffix)+" is a link to "+
			filepath.Join(home, codexConfigFile)+", so this makes "+in.Profile.Display+" the default for all of Codex")
	}

	return append(notes, codexNotes(in, home, out)...), nil
}

// codexProfileIsDefault reports whether an install into hep's profile lands
// in config.toml, which the profile is another name of.
func codexProfileIsDefault(in PlanInput, home string) bool {
	return !in.MakeDefault && codexProfileFile(home, in.Profile.Provider) == filepath.Join(home, codexConfigFile)
}

// codexNotes says which models Codex starts on once out is written, and what
// hep knows about them.
func codexNotes(in PlanInput, home string, out *planned) []string {
	catalog := in.CodexCatalog
	if in.Auth == AuthKey {
		catalog = CodexKeyCatalog(in.Models)
	}

	models := codexModels(&Install{Files: out.records}, home, in.Profile.Provider, func(path string) []byte {
		for _, change := range out.changes {
			if change.Path == path {
				return change.After
			}
		}

		return codexContent(path)
	})

	var notes []string

	for _, model := range models {
		if note := model.Note(in.Profile, catalog); note != "" {
			notes = append(notes, note)
		}
	}

	return notes
}

// CodexKeyCatalog is the catalog of an install with a key: its models.
func CodexKeyCatalog(models []Model) CodexCatalog {
	catalog := CodexCatalog{Workspace: "the key's workspace", Models: make([]string, len(models)), Shared: true}
	for i := range models {
		catalog.Models[i] = models[i].ID
	}

	return catalog
}

// CodexModel is a model Codex starts on with hepos that is set in File.
type CodexModel struct {
	ID   string
	File string
	// Written is whether hep took it from a workspace's list; else it is the
	// person's, in config.toml.
	Written bool
	// inherited is whether hep's profile gets it from config.toml.
	inherited bool
}

// Note says what hep knows about the model from catalog, never more: a Codex
// that signs in itself may be in another workspace. "" is nothing to say.
func (m CodexModel) Note(profile Profile, catalog CodexCatalog) string {
	note := "Codex starts on " + Clean(m.ID, maxClaim) + ", set in " + m.File
	listed := slices.Contains(catalog.Models, m.ID)

	switch {
	case len(catalog.Models) == 0 && m.Written, listed && catalog.Shared:
		return ""
	case len(catalog.Models) == 0:
		note += ". hep has not compared it with your workspace's models. If hepos refuses it, pick another with " +
			"/model in Codex"
		if m.inherited {
			note += ", or run `" + profile.loginCommand() + "` and then `hep install --harness codex --env " +
				profile.Name + "`"
		}

		return note
	case listed:
		note += ", which " + catalog.Workspace + " lists"
	default:
		note += ", which " + catalog.Workspace + " does not list"
	}

	if catalog.Shared {
		return note + "; pick another with /model in Codex"
	}

	return note + ". Codex picks its own workspace when it signs in; if that one refuses the model, pick another " +
		"with /model in Codex"
}

// codexModels are the models Codex starts on where it uses provider: in hep's
// profile and, once it is the default, everywhere. read is a file's content
// and install what hep wrote. A model the person picked in hep's profile came
// from Codex's own list, so there is nothing to say about it.
func codexModels(install *Install, home, provider string, read func(path string) []byte) []CodexModel {
	config, profile := filepath.Join(home, codexConfigFile), codexProfileFile(home, provider)

	model := func(file string) CodexModel {
		value, managed := codexRecorded(install, file, codexModelKey)
		current, found, err := edit.TOMLGetKey(read(file), codexModelKey)

		return CodexModel{
			ID: codexText(read(file), codexModelKey), File: file,
			Written: managed && err == nil && found && digest(current) == value.Hash,
		}
	}

	var models []CodexModel

	base := model(config)

	if profile != config && codexText(read(profile), codexProviderKey) == provider {
		own := model(profile)
		if own.Written {
			models = append(models, own)
		}

		base.inherited = own.ID == ""
	}

	if base.ID != "" && (base.inherited || codexText(read(config), codexProviderKey) == provider) {
		models = append(models, base)
	}

	return models
}

// CodexState is what Codex's configuration makes of a Gateway install.
type CodexState struct {
	// WebSearch are the files that select hepos without turning off Codex's
	// web search, which the Gateway refuses on some models and plans.
	WebSearch []string
	// MadeDefault is whether the install made hepos Codex's default
	// (--make-default).
	MadeDefault bool
	// WebSearchOff are the files where hep turned web search off that no
	// longer select hepos: it stays off for the provider they select now.
	WebSearchOff []string
	// Models are the models set where Codex starts with hepos.
	Models []CodexModel
	// Device is whether Codex can sign in with a link and a code.
	Device bool
	// FileStore is whether Codex keeps its sign-in in a file of its own instead
	// of the OS credential store.
	FileStore bool
}

// InspectCodex reads the Codex configuration of install, changing nothing.
func InspectCodex(install *Install, profile Profile) (CodexState, error) {
	home := codexInstallHome(install, profile.Provider)
	if home == "" {
		return CodexState{}, nil
	}

	state := CodexState{Models: codexModels(install, home, profile.Provider, codexContent)}

	raw, found, err := edit.TOMLGetTable(codexContent(filepath.Join(home, codexConfigFile)),
		"model_providers", profile.Provider, "gateway_oauth")
	if err == nil && found {
		var oauth struct {
			Device string `json:"device_authorization_url"`
			Store  string `json:"credentials_store"`
		}

		if sonic.Unmarshal(raw, &oauth) == nil {
			state.Device, state.FileStore = oauth.Device != "", oauth.Store == codexInFile
		}
	}

	files, err := codexConfigs(home, profile.Provider)
	if err != nil {
		return CodexState{}, err
	}

	config := filepath.Join(home, codexConfigFile)
	_, inConfig := codexRecorded(install, config, codexProviderKey)
	state.MadeDefault = inConfig && codexProfileFile(home, profile.Provider) != config

	for _, file := range files {
		content := codexContent(file)
		off := codexText(content, codexWebSearchKey) == codexWebSearchOff
		_, ours := codexRecorded(install, file, codexWebSearchKey)
		_, selected := codexRecorded(install, file, codexProviderKey)

		switch {
		case selected && ours:
			// hep wrote both: a change is drift.
		case codexText(content, codexProviderKey) == profile.Provider && !off:
			state.WebSearch = append(state.WebSearch, file)
		case off && ours && !hepProvider(codexText(content, codexProviderKey)):
			state.WebSearchOff = append(state.WebSearchOff, file)
		}
	}

	return state, nil
}

// hepProvider reports whether id is hepos's provider in any environment.
func hepProvider(id string) bool {
	for _, profile := range profiles {
		if profile.Provider == id {
			return true
		}
	}

	return false
}

// codexInstallHome is Codex's home as install recorded it: the directory of
// the file that holds hep's provider.
func codexInstallHome(install *Install, provider string) string {
	for path, record := range install.Files {
		for _, value := range record.Values {
			if value.Kind == KindTOMLTable && slices.Equal(value.Path, []string{"model_providers", provider}) {
				return filepath.Dir(path)
			}
		}
	}

	return ""
}

// leavesCodexHome reports whether an install into home takes hep's provider
// out of the config.toml of another one (CODEX_HOME changed).
func leavesCodexHome(previous *Install, home, provider string) bool {
	if previous == nil {
		return false
	}

	old := codexInstallHome(previous, provider)

	return old != "" && resolvedOrClean(filepath.Join(old, codexConfigFile)) !=
		resolvedOrClean(filepath.Join(home, codexConfigFile))
}

// releaseCodexProvider extends out, which takes a Codex install out of its
// home: provider is deselected in every file there that names it, whoever
// wrote that, because Codex does not start while model_provider names a
// provider it does not have. Files out keeps managing are left alone.
func releaseCodexProvider(install *Install, provider string, out *planned) error {
	home := codexInstallHome(install, provider)
	if home == "" {
		return nil
	}

	files, err := codexConfigs(home, provider)
	if err != nil {
		return err
	}

	seen := map[string]bool{}
	for path := range out.records {
		seen[resolvedOrClean(path)] = true
	}

	for _, change := range out.changes {
		seen[change.id.target] = true

		if !change.release {
			continue
		}

		if err = deselectCodexProvider(change, provider, out); err != nil {
			return err
		}
	}

	for _, file := range files {
		id, err := identify(file)
		if err != nil || seen[id.target] {
			continue
		}

		seen[id.target] = true

		content, exists, mode, err := readFile(file)
		if err != nil || !exists {
			continue
		}

		change := &Change{
			record: &FileRecord{Existed: true}, Path: file, Before: content, After: content, Mode: mode,
			Existed: true, release: true, id: id, backup: install.Files[file] == nil,
		}
		if err = deselectCodexProvider(change, provider, out); err != nil {
			return err
		}

		if string(change.After) != string(content) {
			out.add(change)
		}
	}

	return nil
}

// deselectCodexProvider takes model_provider out of what change writes when it
// names provider.
func deselectCodexProvider(change *Change, provider string, out *planned) error {
	if change.Delete || codexText(change.After, codexProviderKey) != provider {
		return nil
	}

	after, err := edit.TOMLDeleteKey(change.After, codexProviderKey)
	if err != nil {
		return layoutError(change.Path, err)
	}

	selection := ValueRecord{Kind: KindTOMLKey, Path: []string{codexProviderKey}}
	if !slices.ContainsFunc(change.values, func(v ValueRecord) bool { return v.key() == selection.key() }) {
		change.values = append(slices.Clone(change.values), selection)
	}

	// No longer the backup byte for byte, so the backup stays.
	if change.Restore != "" {
		out.kept = append(out.kept, KeptBackup{File: change.Path, Backup: change.Restore})
		change.Restore = ""
	}

	change.After = after
	change.Delete = !change.record.Existed && emptyDocument(after)

	return nil
}

// CodexMaySignIn reports whether the Codex of install may keep a gateway sign-in:
// it has one of the files it keeps those in, encrypted beside a key in the OS
// credential store, or plain without one (openai/codex, oauth_session_storage.rs).
// The encrypted one does not say of which gateways.
func CodexMaySignIn(install *Install) bool {
	for path := range install.Files {
		for _, name := range []string{"gateway_oauth.age", "gateway_oauth.json"} {
			if credentialPathMayExist(filepath.Join(filepath.Dir(path), "secrets", name)) {
				return true
			}
		}
	}

	return false
}
