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

// A 404 for a path the server has no route for, as an older server answers a newer route, is
// told apart from a 404 the route itself gives.
func TestANoRouteAnswerIsToldApart(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		want   bool
	}{
		{404, `{"error":{"code":"not_found","message":"No route has this path; check the address against SPEC.md."}}`, true},
		{404, `{"error":{"code":"not_found","message":"No route has this path."}}`, true},
		{404, `{"error":{"code":"not_found","message":"The session \"x\" has no status now."}}`, false},
		{405, `{"error":{"code":"invalid","message":"No route has this path."}}`, false},
		{404, `<html>not found</html>`, false},
	} {
		if got := answerError(c.status, c.body).IsNoRoute(); got != c.want {
			t.Errorf("%d %s: %v", c.status, c.body, got)
		}
	}
}
