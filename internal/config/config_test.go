package config_test

import (
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

func TestPaths(t *testing.T) {
	t.Parallel()

	source := config.Source{"HOME": "/home/ada"}

	dir, err := source.Dir()
	if err != nil || dir != "/home/ada/.config/hep" {
		t.Fatalf("Dir = %q, %v", dir, err)
	}

	data, err := source.DataHome()
	if err != nil || data != "/home/ada/.local/share" {
		t.Fatalf("DataHome = %q, %v", data, err)
	}

	source["XDG_CONFIG_HOME"] = "/xdg/config"
	source["XDG_DATA_HOME"] = "relative/is/ignored"

	if dir, err = source.Dir(); err != nil || dir != "/xdg/config/hep" {
		t.Fatalf("Dir with XDG_CONFIG_HOME = %q, %v", dir, err)
	}

	if data, err = source.DataHome(); err != nil || data != "/home/ada/.local/share" {
		t.Fatalf("DataHome with a relative XDG_DATA_HOME = %q, %v", data, err)
	}
}

func TestHomeMustBeAbsolute(t *testing.T) {
	t.Parallel()

	for _, home := range []string{"", "relative", "  "} {
		if _, err := (config.Source{"HOME": home}).Home(); err == nil {
			t.Fatalf("HOME=%q must be refused", home)
		}
	}
}
