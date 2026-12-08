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
