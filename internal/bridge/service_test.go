package bridge

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/svcunit"
)

// service_tests::the_bridge_runs_bridge_run_with_its_config
func TestTheBridgeRunsBridgeRunWithItsConfig(t *testing.T) {
	got := runArgs("/h/.config/myllra/bridge.toml")
	if want := []string{"bridge", "run", "--config", "/h/.config/myllra/bridge.toml"}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if DefaultLabel() == LegacyLabel() {
		t.Fatal("the labels are the same")
	}
	want := "myllra-bridge"
	if runtime.GOOS == "darwin" {
		want = "dev.sourceful.myllra.bridge"
	}
	if DefaultLabel() != want || strings.Replace(DefaultLabel(), "myllra", "myller", 1) != LegacyLabel() {
		t.Fatal(DefaultLabel(), LegacyLabel())
	}
	unlessStubbed(t, func() {
		if err := svcunit.ValidateLabel(DefaultLabel()); err != nil {
			t.Fatal(err)
		}
		if err := svcunit.ValidateLabel(LegacyLabel()); err != nil {
			t.Fatal(err)
		}
	})
}

// What Rust's Path::parent gives for each, from the Rust build ("." where it gives None).
func TestParentDirIsRustsPathParent(t *testing.T) {
	cases := map[string]string{
		"":                             ".",
		"/":                            ".",
		"//":                           ".",
		".":                            "",
		"./":                           "",
		"./.":                          "",
		"./x":                          ".",
		"..":                           "",
		"../x":                         "..",
		"bridge.json":                  "",
		"/bridge.json":                 "/",
		"/home/x/state/bridge.json":    "/home/x/state",
		"/home//x/./state/bridge.json": "/home//x/./state",
		"a//b":                         "a",
		"a/./b":                        "a",
		"a/b/":                         "a",
		"a/b/.":                        "a",
		"a/..":                         "a",
		"/a/":                          "/",
		"x/./":                         "",
		".x/y":                         ".x",
		"/./a":                         "/",
	}
	for in, want := range cases {
		if got := rustParent(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestUninstallServiceRemovesTheFile(t *testing.T) {
	home := t.TempDir()
	label := "test.myllra.bridge"
	unlessStubbed(t, func() {
		path := svcunit.ServiceFilePath(home, label)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(path, []byte("unit"), 0o600)
		r, stdout, _ := bridgeRun(map[string]string{"HOME": home}, true)
		if _, err := uninstallService(r, Command{Name: "uninstall-service", Label: &label, NoUnload: true}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), `"removed":true`) || onDisk(path) {
			t.Fatalf("%s", stdout)
		}
	})
}

func TestInstallServiceDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "bridge.toml")
	label := "test.myllra.bridge"
	unlessStubbed(t, func() {
		if err := os.WriteFile(cfgPath, []byte(StarterTOML()), 0o600); err != nil {
			t.Fatal(err)
		}
		r, stdout, stderr := bridgeRun(map[string]string{"HOME": home, "PATH": "/usr/bin:/bin"}, true)
		if _, err := installService(r, Command{Name: "install-service", Config: &cfgPath, Label: &label, DryRun: true}); err != nil {
			t.Fatal(err)
		}
		out := stdout.String()
		if !strings.Contains(out, `"loaded":false`) || !strings.Contains(out, cfgPath) || !strings.Contains(out, "bridge") {
			t.Fatalf("%s", out)
		}
		if onDisk(svcunit.ServiceFilePath(home, label)) {
			t.Fatal("--dry-run wrote the service file")
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr %q", stderr)
		}
	})
}

func TestInstallServiceNotesALegacyBridge(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "bridge.toml")
	label := "test.myllra.bridge"
	unlessStubbed(t, func() {
		_ = os.WriteFile(cfgPath, []byte(StarterTOML()), 0o600)
		legacy := svcunit.ServiceFilePath(home, LegacyLabel())
		_ = os.MkdirAll(filepath.Dir(legacy), 0o700)
		_ = os.WriteFile(legacy, []byte("old"), 0o600)
		r, _, stderr := bridgeRun(map[string]string{"HOME": home, "PATH": "/usr/bin:/bin"}, true)
		if _, err := installService(r, Command{Name: "install-service", Config: &cfgPath, Label: &label, NoLoad: true}); err != nil {
			t.Fatal(err)
		}
		want := "a bridge service from before the rename is still installed at " + legacy +
			"; stop it so two bridges do not answer the same messages: myllra bridge uninstall-service --label " + LegacyLabel() + "\n"
		if stderr.String() != want {
			t.Fatalf("stderr %q", stderr)
		}
	})
}
