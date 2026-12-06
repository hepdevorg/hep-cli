package config

import (
	"slices"
	"strings"
)

// baseNames are the variables every child program may read from hep's
// environment, by upper-cased name (Windows spells some of them in mixed
// case): where it runs, its locale and temporary files and the XDG
// directories. Everything else, including hep's own HEP_* keys, any provider
// key the person exported and proxy URLs (which can carry a password), stays
// in hep unless the child's purpose names it (the groups below). Names are
// exact: no prefix or wildcard admits a variable nobody reviewed.
var baseNames = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TERM": true, "NO_COLOR": true,
	"TMPDIR": true, "TMP": true, "TEMP": true, "TZ": true, "LANG": true, "LANGUAGE": true,
	"LC_ALL": true, "LC_CTYPE": true, "LC_COLLATE": true, "LC_MESSAGES": true, "LC_MONETARY": true,
	"LC_NUMERIC": true, "LC_TIME": true, "LC_PAPER": true, "LC_NAME": true, "LC_ADDRESS": true,
	"LC_TELEPHONE": true, "LC_MEASUREMENT": true, "LC_IDENTIFICATION": true,
	"XDG_RUNTIME_DIR": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true,
	"XDG_STATE_HOME": true,
	"USERPROFILE":    true, "APPDATA": true, "LOCALAPPDATA": true, "SYSTEMROOT": true, "SYSTEMDRIVE": true,
	"WINDIR": true, "COMSPEC": true, "PATHEXT": true, "PROGRAMFILES": true, "PROGRAMFILES(X86)": true,
	"PROGRAMDATA": true, "HOMEDRIVE": true, "HOMEPATH": true, "USERNAME": true, "USERDOMAIN": true,
	"OS": true, "PROCESSOR_ARCHITECTURE": true, "NUMBER_OF_PROCESSORS": true,
}

// Variable groups a purpose adds to the base ones, by exact name. They are
// not a sandbox: the XDG directories select the configuration a tool reads
// and a custom CA decides whom it trusts.
var (
	// NetworkNames are for children that do network I/O (the npm install,
	// the pinned Registry tools and their git, Approvals' git): the proxy
	// the person's network needs (a proxy URL can carry a password, so no
	// probe, opener or harness detection gets it) and the CA settings of
	// the tools involved.
	NetworkNames = []string{
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH",
	}
	// NodeNames are for children that run Node.js: the version manager that
	// finds the node binary, and Node's trust store. Never NODE_OPTIONS.
	NodeNames = []string{"VOLTA_HOME", "NODE_USE_SYSTEM_CA", "NODE_EXTRA_CA_CERTS"}
	// NPMNames are the npm settings (npm_config_*) the pinned install may
	// read from the environment, none of which holds a credential or selects
	// npm's configuration files, scripts shell or node options. The
	// registry is absent on purpose: a registry URL can carry a password.
	// the Registry toolbox forwards the person's mirror to npm ci alone, once it
	// is checked to be a plain https URL.
	NPMNames = []string{
		"NPM_CONFIG_CACHE", "NPM_CONFIG_OFFLINE", "NPM_CONFIG_PREFER_OFFLINE", "NPM_CONFIG_LOGLEVEL", "NPM_CONFIG_FUND",
		"NPM_CONFIG_AUDIT", "NPM_CONFIG_UPDATE_NOTIFIER", "NPM_CONFIG_CAFILE", "NPM_CONFIG_STRICT_SSL",
	}
	// BrowserNames let the opener of the person's browser find their
	// session. XDG_ACTIVATION_TOKEN is not among them: it is a one-use
	// token for the process that holds it.
	BrowserNames = []string{
		"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "BROWSER", "DBUS_SESSION_BUS_ADDRESS", "DESKTOP_SESSION",
		"XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP", "XDG_DATA_DIRS", "XDG_CONFIG_DIRS",
	}
	// GitNames let Approvals' git find the repository and the configuration
	// the person chose, and keep its partial-clone behavior (a lazy fetch
	// authenticates through the SSH agent unless the caller turned it off).
	// Never GIT_CONFIG_COUNT and GIT_CONFIG_VALUE_*, which can hold a header
	// with a key. The Registry's git gets no SSH agent.
	GitNames = []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_NOSYSTEM", "GIT_EXEC_PATH", "GIT_NAMESPACE", "GIT_NO_LAZY_FETCH", "SSH_AUTH_SOCK",
	}
	// HarnessNames are the directories the coding harnesses read their
	// configuration and stores from (paths, no credential), and VOLTA_HOME,
	// which Volta's shims of npm-installed harness binaries need to resolve.
	HarnessNames = []string{
		"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "PI_CONFIG_DIR", "PI_PROFILE",
		"OPENCODE_CONFIG_DIR", "OPENCODE_DB", "VOLTA_HOME",
	}
	// DestinationNames are the directory variables the pinned Registry
	// installers read to decide where an install goes, and hep verifies
	// against: agnthub 0.11.0 (harness/claude.go, codex.go, omp.go, mcp.go,
	// opencode.go: CLAUDE_CONFIG_DIR, CODEX_HOME, PI_CONFIG_DIR,
	// PI_CODING_AGENT_DIR, PI_PROFILE, OPENCODE_CONFIG_DIR and the XDG
	// directories of the base set) and the skills CLI 1.9.0 (CLAUDE_CONFIG_DIR,
	// CODEX_HOME and the XDG directories). Paths and a profile name, no
	// credential.
	DestinationNames = []string{
		"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "PI_CONFIG_DIR", "PI_PROFILE", "OPENCODE_CONFIG_DIR",
	}
)

// Names joins variable groups.
func Names(groups ...[]string) []string { return slices.Concat(groups...) }

// Child is the environment of a child program, as NAME=value entries in
// name order: the variables of s in the base set or in names (exact,
// case-insensitive), then extra, which hep sets for this child alone and so
// replaces the same name in any case. A child that is launched with a key
// gets it only through extra.
func (s Source) Child(extra map[string]string, names ...string) []string {
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[strings.ToUpper(name)] = true
	}

	overridden := make(map[string]bool, len(extra))
	for name := range extra {
		overridden[strings.ToUpper(name)] = true
	}

	kept := make(map[string]string, len(extra)+len(baseNames))

	for name, value := range s {
		upper := strings.ToUpper(name)
		if (baseNames[upper] || allowed[upper]) && !overridden[upper] {
			kept[name] = value
		}
	}

	for name, value := range extra {
		kept[name] = value
	}

	return entries(kept)
}

// Select is the variables of s named in names (exact), as NAME=value
// entries in name order, set ones only.
func (s Source) Select(names []string) []string {
	kept := make(map[string]string, len(names))

	for _, name := range names {
		if value := s.Get(name); value != "" {
			kept[name] = value
		}
	}

	return entries(kept)
}

func entries(vars map[string]string) []string {
	env := make([]string, 0, len(vars))
	for name, value := range vars {
		env = append(env, name+"="+value)
	}

	slices.Sort(env)

	return env
}
