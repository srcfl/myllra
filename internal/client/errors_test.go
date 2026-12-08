package client

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"syscall"
	"testing"
)

// A transport error reads as the Rust build's innermost cause did: the OS error as io::Error
// printed it (rustcompat.OSError, musl's texts), or hyper's words for a connection that closed.
func TestATransportErrorReadsAsItsRootCause(t *testing.T) {
	wrapped := fmt.Errorf("dial: %w", &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED})
	if got := rootCause(&url.Error{Op: "Get", URL: "http://x", Err: wrapped}); runtime.GOOS == "linux" && got != "Connection refused (os error 111)" {
		t.Fatal(got)
	}
	if got := rootCause(fmt.Errorf("read: %w", io.ErrUnexpectedEOF)); got != "connection closed before message completed" {
		t.Fatal(got)
	}
	if got := rootCause(errors.New("outer")); got != "outer" {
		t.Fatal(got)
	}
}
