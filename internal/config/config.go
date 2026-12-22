// Package config is the injectable process environment of the hep command and
// the paths derived from it. Commands read the environment only through a
// Source, so tests run every command against a fixture home directory.
package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Source is a snapshot of environment variables.
type Source map[string]string

// FromEnviron snapshots the process environment.
func FromEnviron() Source {
	source := Source{}

	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			source[key] = value
		}
	}

	return source
}

// Environ is the snapshot as "KEY=value" entries, as os.Environ lists them.
func (s Source) Environ() []string {
	environ := make([]string, 0, len(s))
	for key, value := range s {
		environ = append(environ, key+"="+value)
	}

	return environ
}

// Get returns the trimmed value of name.
func (s Source) Get(name string) string {
	return strings.TrimSpace(s[name])
}

// Home is the user's home directory ($HOME). It must be absolute.
func (s Source) Home() (string, error) {
	home := s.Get("HOME")
	if home == "" || !filepath.IsAbs(home) {
		return "", errors.New("HOME must be set to an absolute path")
	}

	return filepath.Clean(home), nil
}

// ConfigHome is $XDG_CONFIG_HOME when absolute, else ~/.config.
func (s Source) ConfigHome() (string, error) {
	if dir := s.Get("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Clean(dir), nil
	}

	home, err := s.Home()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, ".config"), nil
}

// DataHome is $XDG_DATA_HOME when absolute, else ~/.local/share.
func (s Source) DataHome() (string, error) {
	if dir := s.Get("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return filepath.Clean(dir), nil
	}

	home, err := s.Home()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, ".local", "share"), nil
}

// StateHome is $XDG_STATE_HOME when absolute, else ~/.local/state.
func (s Source) StateHome() (string, error) {
	if dir := s.Get("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Clean(dir), nil
	}

	home, err := s.Home()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, ".local", "state"), nil
}

// CacheHome is $XDG_CACHE_HOME when absolute, else ~/.cache.
func (s Source) CacheHome() (string, error) {
	if dir := s.Get("XDG_CACHE_HOME"); filepath.IsAbs(dir) {
		return filepath.Clean(dir), nil
	}

	home, err := s.Home()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, ".cache"), nil
}

// Dir is hep's own configuration directory, <ConfigHome>/hep.
func (s Source) Dir() (string, error) {
	base, err := s.ConfigHome()
	if err != nil {
		return "", err
	}

	return filepath.Join(base, "hep"), nil
}
