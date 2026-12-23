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
	"time"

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
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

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

// codexConfigs are the configuration files in Codex's home: config.toml, then
// every profile (<name>.config.toml) by name.
func codexConfigs(home string) ([]string, error) {
	entries, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	files := []string{filepath.Join(home, codexConfigFile)}

	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), codexProfileSuffix) {
			files = append(files, filepath.Join(home, entry.Name()))
		}
	}

	return files, nil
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

// codexSelecting lists the files in Codex's home that select provider though
// hep did not write it there: Codex's own menus save it as the default, in
// config.toml or in the profile it runs. A selection hep wrote (previous)
// counts as what it replaced.
func codexSelecting(previous *Install, home, provider string) ([]string, error) {
	files, err := codexConfigs(home)
	if err != nil {
		return nil, err
	}

	var selecting []string

	for _, file := range files {
		content := codexContent(file)

		record, _, err := previousRecord(previous, file)
		if err != nil {
			continue // A dangling symlink: Codex reads nothing there.
		}

		if record != nil {
			for _, value := range record.Values {
				if value.Kind != KindTOMLKey || value.Path[0] != codexProviderKey {
					continue
				}

				if content, err = restoreValue(file, value, content, false, &conflicts{}); err != nil {
					return nil, err
				}
			}
		}

		if codexText(content, codexProviderKey) == provider {
			selecting = append(selecting, file)
		}
	}

	return selecting, nil
}

// selectingCodex is codexSelecting for a plan, saying which files get the
// settings they lack.
func selectingCodex(previous *Install, in PlanInput) ([]string, error) {
	home, err := codexHome(in)
	if err != nil {
		return nil, err
	}

	files, err := codexSelecting(previous, home, in.Profile.Provider)
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		if codexText(codexContent(file), codexWebSearchKey) != codexWebSearchOff {
			in.warn("Codex itself made " + in.Profile.Display + " its provider in " + file + ", with its web " +
				"search on, which models such as Claude refuse; hep turns that off there")
		}
	}

	return files, nil
}

// warnCodexModels says which models Codex would start on, once changes are
// written, that the workspace does not list or that hep could not check.
func warnCodexModels(in PlanInput, changes []*Change) error {
	home, err := codexHome(in)
	if err != nil {
		return err
	}

	listed := in.CodexModels
	if in.Auth == AuthKey {
		listed = make([]string, len(in.Models))
		for i := range in.Models {
			listed[i] = in.Models[i].ID
		}
	}

	models := codexModels(home, in.Profile.Provider, func(path string) []byte {
		for _, change := range changes {
			if change.Path == path {
				return change.After
			}
		}

		return codexContent(path)
	})

	for _, model := range models {
		if problem := model.Problem(in.Profile, listed); problem != "" {
			in.warn(problem)
		}
	}

	return nil
}

// CodexModel is a model Codex starts on with hepos that is set in File.
type CodexModel struct {
	ID   string
	File string
	// own is whether hep took it from the workspace's list, or the person
	// picked it in Codex from that list in hep's own profile; inherited is
	// whether that profile gets it from config.toml.
	own, inherited bool
}

// Problem says why Codex may start on a model hepos refuses, given the models
// the workspace of profile lists (none: not read); "" when it is listed.
func (m CodexModel) Problem(profile Profile, listed []string) string {
	start := "Codex starts on " + Clean(m.ID, maxClaim) + ", set in " + m.File

	switch {
	case slices.Contains(listed, m.ID) || len(listed) == 0 && m.own:
		return ""
	case len(listed) > 0:
		return start + ", which your workspace does not list; pick another with /model in Codex"
	}

	problem := start + "; hep could not check that your workspace lists it. If hepos refuses it, pick another " +
		"with /model in Codex"
	if m.inherited {
		problem += ", or run `" + profile.loginCommand() + "` and then `hep install gateway --harness codex --env " +
			profile.Name + "` to start `codex --profile " + profile.Provider + "` on one it lists"
	}

	return problem
}

// Outside reports whether the model came from neither hep nor its profile.
func (m CodexModel) Outside() bool { return !m.own }

// codexModels are the models Codex starts on where it uses provider: in hep's
// profile and, once it is the default, everywhere. read is a file's content.
func codexModels(home, provider string, read func(path string) []byte) []CodexModel {
	config, profile := filepath.Join(home, codexConfigFile), filepath.Join(home, provider+codexProfileSuffix)
	base := CodexModel{ID: codexText(read(config), codexModelKey), File: config}

	var models []CodexModel

	if content := read(profile); codexText(content, codexProviderKey) == provider {
		if own := codexText(content, codexModelKey); own != "" {
			models = append(models, CodexModel{ID: own, File: profile, own: true})
		} else {
			base.inherited = true
		}
	}

	if base.inherited || codexText(read(config), codexProviderKey) == provider {
		models = append(models, base)
	}

	return slices.DeleteFunc(models, func(m CodexModel) bool { return m.ID == "" })
}

// CodexState is what Codex's configuration makes of a Gateway install.
type CodexState struct {
	// WebSearch are the files that select hepos without turning off Codex's
	// web search, which the Gateway's translated models refuse.
	WebSearch []string
	// Models are the models set where Codex starts with hepos.
	Models []CodexModel
	// Device is whether Codex can sign in with a link and a code.
	Device bool
}

// InspectCodex reads the Codex configuration of install, changing nothing.
func InspectCodex(install *Install, profile Profile) (CodexState, error) {
	home := codexInstallHome(install, profile.Provider)
	if home == "" {
		return CodexState{}, nil
	}

	state := CodexState{Models: codexModels(home, profile.Provider, codexContent)}

	for i := range state.Models {
		model := &state.Models[i]
		if record := install.Files[model.File]; record != nil {
			model.own = model.own || slices.ContainsFunc(record.Values, func(v ValueRecord) bool {
				return v.Kind == KindTOMLKey && v.Path[0] == codexModelKey
			})
		}
	}

	raw, found, err := edit.TOMLGetTable(codexContent(filepath.Join(home, codexConfigFile)),
		"model_providers", profile.Provider, "gateway_oauth")
	if err == nil && found {
		var oauth struct {
			Device string `json:"device_authorization_url"`
		}

		state.Device = sonic.Unmarshal(raw, &oauth) == nil && oauth.Device != ""
	}

	files, err := codexSelecting(install, home, profile.Provider)
	if err != nil {
		return CodexState{}, err
	}

	for _, file := range files {
		if codexText(codexContent(file), codexWebSearchKey) != codexWebSearchOff {
			state.WebSearch = append(state.WebSearch, file)
		}
	}

	return state, nil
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

// releaseCodexProvider extends the uninstall out of a Codex install: provider
// is deselected in every file that names it, whoever wrote that, because Codex
// does not start while model_provider names a provider it does not have.
func releaseCodexProvider(install *Install, provider string, out *planned) error {
	home := codexInstallHome(install, provider)
	if home == "" {
		return nil
	}

	files, err := codexConfigs(home)
	if err != nil {
		return err
	}

	seen := map[string]bool{}

	for _, change := range out.changes {
		seen[change.id.target] = true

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
