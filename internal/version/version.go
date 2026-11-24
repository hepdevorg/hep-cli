// Package version reports the build of the hep binary.
package version

import (
	"runtime"
	"runtime/debug"
)

// Version is the release version, set at link time by `make release`
// (`-X github.com/hepdevorg/hep-cli/internal/version.Version=v0.1.0-qa.1`).
// Development builds report "dev".
var Version = "dev"

// Commit is the release commit, set at link time by `make release`, which
// builds without Go's VCS stamping (it would embed locally visible tags).
// Development builds read the stamped revision instead.
var Commit = ""

// Info describes one build.
type Info struct {
	Version  string `json:"version"`
	Commit   string `json:"commit,omitempty"`
	Modified bool   `json:"modified,omitempty"`
	Go       string `json:"go"`
	Platform string `json:"platform"`
}

// Current reads the build: the linked version, and the VCS revision Go
// stamped into the binary when it was built from a checkout.
func Current() Info {
	info := Info{Version: Version, Commit: Commit, Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	if info.Commit != "" {
		return info
	}

	build, ok := debug.ReadBuildInfo()
	if !ok {
		return info
	}

	for _, setting := range build.Settings {
		switch setting.Key {
		case "vcs.revision":
			info.Commit = setting.Value
		case "vcs.modified":
			info.Modified = setting.Value == "true"
		}
	}

	return info
}
