package testkit

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// TestBin is the variable that names another myllra binary to test, such as the Rust build:
// the tests then run that binary as the command line, and Start runs it as myllra serve in a
// process of its own, so they check that build from the outside, through the same contract. A
// relative path is taken from the module's root, where go.mod is.
const TestBin = "MYLLRA_TEST_BIN"

var (
	// mainRan is set by Main, which removes the binary built for the tests.
	mainRan atomic.Bool
	built   struct {
		once      sync.Once
		dir, path string
		err       error
	}
)

// Main runs a package's tests, then removes what testkit kept for the whole test binary: the
// myllra binary built for it, and the session that holds its test database slots. A package
// whose tests run the binary must use it:
//
//	func TestMain(m *testing.M) { testkit.Main(m) }
func Main(m *testing.M) {
	mainRan.Store(true)
	code := m.Run()
	if built.dir != "" {
		_ = os.RemoveAll(built.dir)
	}
	slots.global.close()
	os.Exit(code)
}

// Binary is the myllra binary the tests run: the one MYLLRA_TEST_BIN names, else this module's
// cmd/myllra, built with CGO_ENABLED=0 the first time a test of this test binary asks.
func Binary(t testing.TB) string {
	t.Helper()
	if bin := externalBinary(t); bin != "" {
		return bin
	}
	if !mainRan.Load() {
		t.Fatal("testkit builds the myllra binary once for a test binary, and testkit.Main removes it " +
			"again: add func TestMain(m *testing.M) { testkit.Main(m) } to this package")
	}
	built.once.Do(build)
	if built.err != nil {
		t.Fatal(built.err)
	}
	return built.path
}

// externalBinary is the binary MYLLRA_TEST_BIN names, made absolute, or "" when it is unset.
func externalBinary(t testing.TB) string {
	t.Helper()
	raw := os.Getenv(TestBin)
	if raw == "" {
		return ""
	}
	path := raw
	if !filepath.IsAbs(path) {
		// go test runs each package's tests in the package's folder; a path given from the
		// root of the checkout would not hold there.
		root, err := moduleRoot()
		if err != nil {
			t.Fatalf("%s is %q, which cannot be made absolute: %v", TestBin, raw, err)
		}
		path = filepath.Join(root, path)
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("%s is %s, which is not a file", TestBin, path)
	}
	return path
}

// moduleRoot is the nearest folder above the working folder that holds a go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the working folder")
		}
		dir = parent
	}
}

// build builds cmd/myllra into a folder of its own, which Main removes.
func build() {
	goTool, err := exec.LookPath("go")
	if err != nil && os.Getenv("GOROOT") != "" {
		goTool, err = filepath.Join(os.Getenv("GOROOT"), "bin", "go"), nil
	}
	if err != nil {
		built.err = fmt.Errorf("go is not on PATH, so the tests cannot build myllra; put it there, or set %s to a myllra binary", TestBin)
		return
	}
	dir, err := os.MkdirTemp("", "myllra-testkit-")
	if err != nil {
		built.err = fmt.Errorf("a folder for the myllra binary: %w", err)
		return
	}
	built.dir = dir
	path := filepath.Join(dir, "myllra")
	cmd := exec.Command(goTool, "build", "-o", path, "github.com/srcfl/myllra/cmd/myllra")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		built.err = fmt.Errorf("go build ./cmd/myllra: %v\n%s", err, out)
		return
	}
	built.path = path
}
