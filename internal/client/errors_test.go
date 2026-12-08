package client

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The Rust build for Linux was linked with musl, so its I/O errors read as musl's strerror; the
// golden file came from std::io::Error::from_raw_os_error there.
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
		if got := osErrorText(syscall.Errno(errno)); got != want {
			t.Errorf("%d: %q, want %q", errno, got, want)
		}
		n++
	}
	if n != 133 {
		t.Fatal(n)
	}
	wrapped := fmt.Errorf("dial: %w", &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED})
	if got := rootCause(&url.Error{Op: "Get", URL: "http://x", Err: wrapped}); got != "Connection refused (os error 111)" {
		t.Fatal(got)
	}
	if got := rootCause(fmt.Errorf("read: %w", io.ErrUnexpectedEOF)); got != "connection closed before message completed" {
		t.Fatal(got)
	}
	if got := rootCause(errors.New("outer")); got != "outer" {
		t.Fatal(got)
	}
	if got := ioText(wrapIO(&os.PathError{Op: "open", Path: "/x", Err: syscall.EACCES})); got != "Permission denied (os error 13)" {
		t.Fatal(got)
	}
}

func TestDebugStringIsRusts(t *testing.T) {
	for in, want := range map[string]string{
		"e\u0301x\"y\\z\n\t\r\x00'é\x7f\u0080\u00a0\u200b\u2028\x1b[31m😀\ufe0f": `"e\u{301}x\"y\\z\n\t\r\0'é\u{7f}\u{80}\u{a0}\u{200b}\u{2028}\u{1b}[31m😀\u{fe0f}"`,
		"\u0301abc":      `"\u{301}abc"`,
		"myllra.example": `"myllra.example"`,
	} {
		if got := debugString(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func TestLossyUTF8ReplacesEachMaximalPartOnce(t *testing.T) {
	for in, want := range map[string]string{
		"ok é":                  "ok é",
		"a\xffb":                "a\ufffdb",
		"\xf0\x9f\x98":          "\ufffd",             // a 4-byte sequence that breaks off
		"\xe0\x80\xaf":          "\ufffd\ufffd\ufffd", // E0 80 is never well-formed
		"\xed\xa0\x80":          "\ufffd\ufffd\ufffd", // a surrogate
		"\xf4\x90\x80\x80":      "\ufffd\ufffd\ufffd\ufffd",
		"\xc3":                  "\ufffd",
		"\xe2\x82x\xe2\x82\xac": "\ufffdx€",
	} {
		if got := lossyUTF8([]byte(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
