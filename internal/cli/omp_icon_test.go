package cli_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/harness"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	ompAgent  = ".omp/agent"
	ompModels = ompAgent + "/models.yml"
)

// ompIcon is what hep names the picture of provider in models.yml. omp reads a
// path once, so another picture must have another name.
func ompIcon(provider string) string {
	return "provider-icons/" + provider + "-" + sha(string(harness.Icon))[:8] + ".png"
}

// withIcon is a models.yml that ends in a block mapping, with the picture hep
// adds to it.
func withIcon(body string) string {
	return body + "providerIcons:\n  hep-qa-infra: " + ompIcon("hep-qa-infra") + "\n"
}

// ompIcons is providerIcons of the models.yml in the agent directory dir.
func (f *fixture) ompIcons(dir string) map[string]string {
	f.t.Helper()

	var config struct {
		Icons map[string]string `yaml:"providerIcons"`
	}

	if err := yaml.Unmarshal([]byte(f.read(dir+"/models.yml")), &config); err != nil {
		f.t.Fatal(err)
	}

	return config.Icons
}

// wantIcon requires that omp finds the hepos picture for provider from dir.
func (f *fixture) wantIcon(dir, provider string) {
	f.t.Helper()

	icon := f.ompIcons(dir)[provider]
	if icon != ompIcon(provider) || f.read(dir+"/"+icon) != string(harness.Icon) {
		f.t.Fatalf("%s in %s has the picture %q", provider, dir, icon)
	}
}

// pictures are the files in the default profile's picture directory.
func (f *fixture) pictures() []string {
	f.t.Helper()

	entries, err := os.ReadDir(f.path(ompAgent + "/provider-icons"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// ompAuth is `install` of omp in both ways to sign in: its arguments and stdin.
var ompAuth = map[string]struct {
	stdin string
	args  []string
}{
	"sign-in": {"", []string{"install", "--yes", "--no-plugin", "--harness", "omp"}},
	"key": {testKey, []string{
		"install", "--yes", "--no-plugin", "--harness", "omp", "--auth", "key", "--key-stdin",
	}},
}

// TestOMPIcon: omp gets the hepos picture beside the provider, a second install
// changes nothing, and uninstall leaves the person's files as they were.
func TestOMPIcon(t *testing.T) {
	t.Parallel()

	for auth, install := range ompAuth {
		for name, body := range map[string]string{
			"no models.yml":         "",
			"a models.yml":          "# mine\nproviders:\n  local:\n    baseUrl: http://localhost:1234/v1 # lm studio\n",
			"pictures of my own":    "providerIcons:\n  local: cpu # mine\n",
			"an empty mapping":      "providerIcons:\nproviders:\n",
			"no newline at the end": "fallbackImageCountBudget: 5",
		} {
			t.Run(auth+"/"+name, func(t *testing.T) {
				t.Parallel()

				f := newFixture(t)
				if body != "" {
					f.write(ompModels, body)
				}

				before := f.snapshot()

				f.mustRun(install.stdin, install.args...)
				f.wantIcon(ompAgent, "hep-qa-infra")

				if strings.Contains(body, "local: cpu") && f.ompIcons(ompAgent)["local"] != "cpu" {
					t.Fatal("the person's own picture changed")
				}

				installed := f.snapshot()

				if stdout := f.mustRun(install.stdin, install.args...); !strings.Contains(stdout, "up to date") {
					t.Fatalf("second install: %q", stdout)
				}

				assertSame(t, installed, f.snapshot(), "second install")

				f.mustRun("", "uninstall", "--yes", "--logout")

				after := withoutManifest(f.snapshot())
				assertSame(t, before, after, "uninstall")

				if f.exists(ompAgent+"/provider-icons") || body == "" && f.exists(ompModels) {
					t.Fatal("uninstall left what hep created")
				}
			})
		}
	}
}

// TestOMPIconEverywhere: every omp profile and both environments have their own
// picture, and whichever goes last takes the files hep created with it.
func TestOMPIconEverywhere(t *testing.T) {
	t.Parallel()

	for _, order := range [][]string{{"qa", "prod"}, {"prod", "qa"}} {
		for _, auth := range ompAuth {
			f := newFixture(t)
			dirs := []string{ompAgent, ".omp/profiles/work/agent"}

			for _, dir := range dirs {
				f.mkdirMode(dir, 0o700)
			}

			before := f.snapshot()

			for _, env := range []string{"qa", "prod"} {
				f.mustRun(auth.stdin, append(slices.Clone(auth.args), "--env", env, "--omp-profile", "all")...)
			}

			for _, dir := range dirs {
				f.wantIcon(dir, "hep-qa-infra")
				f.wantIcon(dir, "hep")
			}

			f.mustRun("", "uninstall", "--yes", "--logout", "--env", order[0])

			left := map[string]string{"qa": "hep", "prod": "hep-qa-infra"}[order[0]]
			for _, dir := range dirs {
				f.wantIcon(dir, left)

				if len(f.ompIcons(dir)) != 1 {
					t.Fatalf("after %s left: %v", order[0], f.ompIcons(dir))
				}
			}

			f.mustRun("", "uninstall", "--yes", "--logout", "--env", order[1])
			assertSame(t, before, withoutManifest(f.snapshot()), "uninstall "+strings.Join(order, ", then "))

			for _, dir := range dirs {
				if f.exists(dir + "/provider-icons") {
					t.Fatalf("%v left the picture directory in %s", order, dir)
				}
			}
		}
	}
}

// TestOMPIconOfThePerson: a picture the person chose or took away, before hep's
// or in its place, stays that way through installs, --force and uninstall.
func TestOMPIconOfThePerson(t *testing.T) {
	t.Parallel()

	for auth, install := range ompAuth {
		for name, choose := range map[string]func(body string) string{
			"an icon":    func(body string) string { return strings.Replace(body, ompIcon("hep-qa-infra"), "cpu", 1) },
			"a picture":  func(body string) string { return strings.Replace(body, ompIcon("hep-qa-infra"), "~/me.png", 1) },
			"no picture": func(body string) string { return strings.Replace(body, withIcon(""), "", 1) },
		} {
			t.Run(auth+"/"+name, func(t *testing.T) {
				t.Parallel()

				f := newFixture(t)
				f.write(ompModels, "# mine\n")
				f.mustRun(install.stdin, install.args...)

				chosen := choose(f.read(ompModels))
				if chosen == f.read(ompModels) {
					t.Fatal("nothing was chosen")
				}

				f.write(ompModels, chosen)

				for _, args := range [][]string{install.args, append(slices.Clone(install.args), "--force"), install.args} {
					f.mustRun(install.stdin, args...)

					if f.read(ompModels) != chosen || len(f.pictures()) != 0 {
						t.Fatalf(
							"install took the choice away, with the pictures %v:\n%s",
							f.pictures(),
							f.read(ompModels),
						)
					}
				}

				if status := f.mustRun("", "status"); strings.Contains(status, "changed since") {
					t.Fatalf("a choice is no damage:\n%s", status)
				}

				f.mustRun("", "uninstall", "--yes")

				if body := f.read(ompModels); body != choose(withIcon("# mine\n")) {
					t.Fatalf("uninstall left:\n%s", body)
				}
			})
		}
	}

	// One chosen before hep came.
	f := newFixture(t)
	f.write(ompModels, "providerIcons:\n  hep-qa-infra: cpu\n")
	before := f.snapshot()
	f.mustRun("", ompAuth["sign-in"].args...)

	if f.read(ompModels) != before[ompModels] || len(f.pictures()) != 0 {
		t.Fatalf("install changed an earlier choice:\n%s", f.read(ompModels))
	}

	f.mustRun("", "uninstall", "--yes", "--logout")
	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
}

// TestOMPIconNeverStopsAnInstall: where hep cannot or must not write
// models.yml, sign-in mode installs without the picture, says nothing, and
// uninstalls.
func TestOMPIconNeverStopsAnInstall(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"broken": "providers: [\n", "in braces": "{providers: {}}\n", "a list": "- a\n",
		"pictures in braces": "providerIcons: {local: cpu}\n", "two documents": "a: 1\n---\nb: 2\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Broken before the first install, and between two.
			for _, later := range []bool{false, true} {
				f := newFixture(t)

				if later {
					f.mustRun("", ompAuth["sign-in"].args...)
				}

				f.write(ompModels, body)

				_, stderr, code := f.run("", ompAuth["sign-in"].args...)
				if code != 0 || strings.Contains(stderr, "models.yml") || f.read(ompModels) != body {
					t.Fatalf("install (later=%v) = %d, %q, models.yml:\n%s", later, code, stderr, f.read(ompModels))
				}

				f.mustRun("", "uninstall", "--yes")

				if f.read(ompModels) != body || f.exists(ompAgent+"/extensions") {
					t.Fatalf("uninstall (later=%v) left models.yml:\n%s", later, f.read(ompModels))
				}
			}
		})
	}

	t.Run("not migrated", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.write(ompAgent+"/models.json", `{"providers":{"local":{"baseUrl":"http://localhost:1234/v1"}}}`)

		_, stderr, code := f.run("", ompAuth["sign-in"].args...)
		if code != 0 || strings.Contains(stderr, "models.") || f.exists(ompModels) || len(f.pictures()) != 0 {
			t.Fatalf("install over a legacy models.json = %d, %q", code, stderr)
		}

		// omp migrates it at its next start; the next install adds the picture.
		if err := os.Remove(f.path(ompAgent + "/models.json")); err != nil {
			t.Fatal(err)
		}

		f.write(ompModels, "providers:\n  local:\n    baseUrl: http://localhost:1234/v1\n")
		f.mustRun("", ompAuth["sign-in"].args...)
		f.wantIcon(ompAgent, "hep-qa-infra")
	})

	t.Run("a link to a directory hep cannot write to", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.write("store/models.yml", "providers:\n")
		f.mkdirMode(ompAgent, 0o700)

		if err := os.Symlink(f.path("store/models.yml"), f.path(ompModels)); err != nil {
			t.Fatal(err)
		}

		f.chmod(f.path("store"), 0o500)
		defer f.chmod(f.path("store"), 0o700)

		f.mustRun("", ompAuth["sign-in"].args...)

		if f.read(ompModels) != "providers:\n" || len(f.pictures()) != 0 {
			t.Fatal("hep wrote a picture nothing names")
		}
	})
}

// TestOMPIconUpgrade: an install of an earlier hep, which wrote no picture or
// another one, gets this one, and the other one goes.
func TestOMPIconUpgrade(t *testing.T) {
	t.Parallel()

	for auth, install := range ompAuth {
		for _, earlier := range []string{"", "provider-icons/hep-qa-infra-0badcafe.png"} {
			t.Run(auth+"/"+filepath.Base(earlier), func(t *testing.T) {
				t.Parallel()

				f := newFixture(t)
				f.mustRun(install.stdin, install.args...)
				f.earlierIcon(earlier)
				f.mustRun(install.stdin, install.args...)
				f.wantIcon(ompAgent, "hep-qa-infra")

				if got := f.pictures(); len(got) != 1 {
					t.Fatalf("pictures after the upgrade: %v", got)
				}

				f.mustRun("", "uninstall", "--yes")

				if f.exists(ompModels) || f.exists(ompAgent+"/provider-icons") {
					t.Fatal("uninstall left what hep created")
				}
			})
		}
	}
}

// earlierIcon makes the install the one of a hep that wrote the picture icon,
// or none when it is empty.
func (f *fixture) earlierIcon(icon string) {
	f.t.Helper()

	current := ompIcon("hep-qa-infra")
	models, picture := f.read(ompModels), f.path(ompAgent+"/"+current)

	if icon == "" {
		models = strings.Replace(models, withIcon(""), "", 1)
	} else {
		models = strings.Replace(models, current, icon, 1)
		f.write(ompAgent+"/"+icon, "another picture")
	}

	if icon == "" {
		f.remove(ompAgent + "/provider-icons")
	} else {
		f.remove(ompAgent + "/" + current)
	}

	if models == "" {
		f.remove(ompModels)
	} else {
		f.write(ompModels, models)
	}

	f.editManifest(func(manifest *gateway.Manifest) {
		files := manifest.Installs["gateway/qa/omp:default"].Files
		config, record := files[f.path(ompModels)], files[picture]
		config.Written = sha(models)
		at := slices.IndexFunc(config.Values, func(v gateway.ValueRecord) bool { return v.Path[0] == "providerIcons" })

		delete(files, picture)

		if icon != "" {
			config.Values[at].Hash = sha(`"` + icon + `"`)
			record.Written, record.Values[0].Hash = sha("another picture"), sha("another picture")
			record.Target = f.path(ompAgent + "/" + icon)
			files[f.path(ompAgent+"/"+icon)] = record
		} else if config.Values = slices.Delete(config.Values, at, at+1); len(config.Values) == 0 {
			delete(files, f.path(ompModels))
		}
	})
}
