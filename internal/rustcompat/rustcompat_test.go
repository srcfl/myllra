package rustcompat

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode"
)

// The golden texts in testdata came from the Rust build's own libraries: {:?},
// String::from_utf8_lossy and url::Url::parse (url 2.5.9).
func TestDebugAndLossyReadAsRustWroteThem(t *testing.T) {
	raw, err := os.ReadFile("testdata/text.json")
	if err != nil {
		t.Fatal(err)
	}
	var gold struct{ Debug, Lossy [][2]string }
	if err := json.Unmarshal(raw, &gold); err != nil {
		t.Fatal(err)
	}
	if len(gold.Debug) < 20 || len(gold.Lossy) < 15 {
		t.Fatalf("golden file too short: %d %d", len(gold.Debug), len(gold.Lossy))
	}
	for _, c := range gold.Debug {
		if got := Debug(c[0]); got != c[1] {
			t.Errorf("Debug(%q) = %s, want %s", c[0], got, c[1])
		}
	}
	for _, c := range gold.Lossy {
		b, err := hex.DecodeString(strings.ReplaceAll(c[0], " ", ""))
		if err != nil {
			t.Fatal(err)
		}
		// The golden value is the {:?} of the mended string.
		if got := Debug(Lossy(b)); got != c[1] {
			t.Errorf("Lossy(%s) = %s, want %s", c[0], got, c[1])
		}
	}
}

// TestDebugEscapesLikeRust195 checks every char against the runs Rust 1.95 (the project's
// toolchain) writes as \u{…} in a str's Debug, both inside a string and at its start
// (testdata/rust_debug_escapes.json, from the "escapes" mode of jsonx's serde oracle, which
// escapes.go is generated from).
func TestDebugEscapesLikeRust195(t *testing.T) {
	raw, err := os.ReadFile("testdata/rust_debug_escapes.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][3]any // place, first char, last char
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for place, prefix := range map[string]string{"inside": "a", "start": ""} {
		want := map[rune]bool{}
		for _, r := range rows {
			if r[0] == place {
				for c := rune(r[1].(float64)); c <= rune(r[2].(float64)); c++ {
					want[c] = true
				}
			}
		}
		if len(want) == 0 {
			t.Fatalf("no runs for %s", place)
		}
		for c := rune(0); c <= unicode.MaxRune; c++ {
			if c >= 0xd800 && c <= 0xdfff {
				continue
			}
			if got := strings.Contains(Debug(prefix+string(c)), `\u{`); got != want[c] {
				t.Errorf("%s U+%04X: Go escapes %v, Rust %v", place, c, got, want[c])
			}
		}
	}
}

// LossyString mends text that came in as a Go string as from_utf8_lossy mends bytes.
func TestLossyStringMatchesFromUTF8Lossy(t *testing.T) {
	const r = "\uFFFD"
	for _, tc := range []struct{ in, want string }{
		{"plain", "plain"},
		{"kupé", "kupé"},
		{"\uFFFD", "\uFFFD"}, // a real replacement character is kept as it is
		{"\xff", r},
		{"\xff\xff", r + r},
		{"\x80", r},
		{"\xc0\x80", r + r},         // overlong lead bytes are never valid
		{"\xc3", r},                 // a cut 2-byte character
		{"\xc3A", r + "A"},          // a lead byte without its continuation
		{"\xe2\x82", r},             // a cut 3-byte character is one
		{"\xe2\x82A", r + "A"},      // and so is one broken off
		{"\xe0\x80\x80", r + r + r}, // overlong 3-byte: E0 takes A0..BF only
		{"\xed\xa0\x80", r + r + r}, // a surrogate: ED takes 80..9F only
		{"\xf0\x90\x80", r},         // a cut 4-byte character
		{"\xf0\x90\x80A", r + "A"},  // and one broken off
		{"\xf4\x90\x80\x80", r + r + r + r},
		{"\xf5\x80", r + r},
		{"a\xf0\x9f\x98\x80b", "a😀b"},
	} {
		if got := LossyString(tc.in); got != tc.want {
			t.Errorf("LossyString(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOSErrorsReadAsTheRustBuildPrintedThem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the table is musl's")
	}
	f, err := os.Open("testdata/musl_errors.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	n := 0
	for lines.Scan() {
		number, want, _ := strings.Cut(lines.Text(), "\t")
		errno, _ := strconv.Atoi(number)
		if got := OSError(syscall.Errno(errno)); got != want {
			t.Errorf("%d: %q, want %q", errno, got, want)
		}
		n++
	}
	if n != 133 {
		t.Fatal(n)
	}
	if got := IOError(&fs.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}); got != "Permission denied (os error 13)" {
		t.Fatal(got)
	}
	if got := IOError(&exec.Error{Name: "claude", Err: exec.ErrNotFound}); got != "No such file or directory (os error 2)" {
		t.Fatal(got)
	}
	if got := IOError(&exec.Error{Name: "./gh", Err: fs.ErrPermission}); got != "Permission denied (os error 13)" {
		t.Fatal(got)
	}
	if got := IOError(errors.New("plain")); got != "plain" {
		t.Fatal(got)
	}
}

func TestReadToStringAndCreateDirAll(t *testing.T) {
	dir := t.TempDir()
	_, err := ReadToString(filepath.Join(dir, "missing"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" && err.Error() != "No such file or directory (os error 2)" {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte{0xff, 'a'}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToString(bad); err == nil || err.Error() != InvalidUTF8 {
		t.Fatal(err)
	}

	deep := filepath.Join(dir, "a", "b", "c")
	if err := CreateDirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CreateDirAll(deep, 0o700); err != nil {
		t.Fatal("an existing folder is fine:", err)
	}
	// A file in the way is "File exists", as mkdir said it; os.MkdirAll says "not a directory".
	err = CreateDirAll(bad, 0o700)
	if err == nil || (runtime.GOOS == "linux" && err.Error() != "File exists (os error 17)") {
		t.Fatal(err)
	}
	err = CreateDirAll(filepath.Join(bad, "under"), 0o700)
	if err == nil || (runtime.GOOS == "linux" && err.Error() != "Not a directory (os error 20)") {
		t.Fatal(err)
	}
}

func TestParentAndJoinPathFollowPathBuf(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"/", "", false}, {"", "", false}, {"a", "", true}, {"a/b", "a", true},
		{"/a", "/", true}, {"a/b/", "a", true}, {"a//b", "a", true}, {"./a", ".", true},
		{".", "", true}, {"/.", "", false}, {"a/.", "", true},
	} {
		got, ok := Parent(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("Parent(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
	for _, c := range []struct {
		base  string
		parts []string
		want  string
	}{
		{"/home/x", []string{".config", "myllra", "bridge.toml"}, "/home/x/.config/myllra/bridge.toml"},
		{"/tmp/xdg/", []string{"myllra"}, "/tmp/xdg/myllra"},
		{"/home/x", []string{"/abs"}, "/abs"},
		{"", []string{"rel"}, "rel"},
		{"a//", []string{"b"}, "a//b"},
		{"/home/x", []string{"a/../b"}, "/home/x/a/../b"},
	} {
		if got := JoinPath(c.base, c.parts...); got != c.want {
			t.Errorf("JoinPath(%q, %q) = %q, want %q", c.base, c.parts, got, c.want)
		}
	}
}

func TestParseURLFailsWhereTheURLCrateFails(t *testing.T) {
	f, err := os.Open("testdata/url_parse.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	n := 0
	for lines.Scan() {
		line := lines.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		input, want, _ := strings.Cut(line, "\t")
		n++
		u, err := ParseURL(input)
		if errText, isErr := strings.CutPrefix(want, "ERR "); isErr {
			if err == nil || err.Error() != errText {
				t.Errorf("ParseURL(%q) = %+v, %v; want error %q", input, u, err, errText)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseURL(%q): %v; want %s", input, err, want)
			continue
		}
		fields := strings.SplitN(strings.TrimPrefix(want, "OK "), "|", 4)
		scheme, host, port := fields[0], fields[1], fields[2]
		if u.Scheme != scheme {
			t.Errorf("ParseURL(%q).Scheme = %q, want %q", input, u.Scheme, scheme)
		}
		if (host != "<none>") != (u.HasHost && !(u.Scheme == "file" && u.Host == "")) {
			t.Errorf("ParseURL(%q) host %q/%v, want %q", input, u.Host, u.HasHost, host)
		}
		// Domains outside ASCII are kept as they are; the HTTP client encodes them on the way.
		if host != "<none>" && !hasNonASCII(input) && !strings.Contains(input, "­") && u.Host != host {
			t.Errorf("ParseURL(%q).Host = %q, want %q", input, u.Host, host)
		}
		if u.Port != port {
			t.Errorf("ParseURL(%q).Port = %q, want %q", input, u.Port, port)
		}
	}
	if n < 70 {
		t.Fatal(n)
	}
}

func TestURLStringIsWhereARequestGoes(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:4242/product.v1.X/Y": "http://127.0.0.1:4242/product.v1.X/Y",
		"http://localhost:80":                  "http://localhost/",
		"http://host?q/product":                "http://host/?q/product",
		`http://host\a\b`:                      "http://host/a/b",
		"http://0x7f.1:9":                      "http://127.0.0.1:9/",
		"HTTPS://[0:0::1]:443/x":               "https://[::1]/x",
		"http://a/b/../c/./d":                  "http://a/c/d",
	} {
		u, err := ParseURL(in)
		if err != nil {
			t.Fatal(in, err)
		}
		if got := u.String(); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
