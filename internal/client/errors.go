package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/render"
)

// ErrorKind tells the failures apart.
type ErrorKind int

const (
	// ErrSetup: the request could not be made (a bad url, a key that cannot go in a header).
	ErrSetup ErrorKind = iota
	// ErrNetwork: no answer (unreachable, broken connection, timeout).
	ErrNetwork
	// ErrAPI: the server answered with its own error body.
	ErrAPI
	// ErrStatus: a status and a body that is not Myllra's, such as a proxy's page.
	ErrStatus
	// ErrAnswer: a success whose body this client could not read; JSON holds it when it is
	// at least JSON, so --json can still print it.
	ErrAnswer
)

// Error is why a call failed. Error() is the one line the command line prints, as the Rust
// build's Display wrote it, without the "myllra: " the caller puts in front.
type Error struct {
	Kind    ErrorKind
	Message string // setup, network (the innermost cause), answer (the problem)
	Status  int
	Detail  *api.ErrorDetail
	JSON    *string
	Cause   error

	// place is the origin the request went to, for a network error; "" says "the server", as
	// for a body that broke off, which reqwest reported without an address.
	place string
	// timeout: the time ran out before an answer came.
	timeout bool
}

func (e *Error) Error() string {
	switch e.Kind {
	case ErrSetup:
		return e.Message
	case ErrNetwork:
		place := e.place
		if place == "" {
			place = "the server"
		}
		if e.timeout {
			return "no answer from " + place + " in time"
		}
		return "could not reach " + place + ": " + render.CleanLine(e.Message)
	case ErrAPI:
		return apiLine(e.Detail)
	case ErrStatus:
		return "the server answered " + statusText(e.Status)
	case ErrAnswer:
		return "the server answered " + statusText(e.Status) +
			" with a body this client cannot read; is myllra older than the server? " +
			render.CleanLine(e.Message)
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

// Code is the server's error code, if it sent one.
func (e *Error) Code() string {
	if e.Kind == ErrAPI && e.Detail != nil {
		return e.Detail.Code
	}
	return ""
}

// IsTransient reports whether trying again may help: no answer, or a 5xx.
func (e *Error) IsTransient() bool {
	switch e.Kind {
	case ErrNetwork:
		return true
	case ErrAPI, ErrStatus:
		return e.Status >= 500 && e.Status <= 599
	}
	return false
}

// apiLine is the server's message and code, and who stands in the way when the error names a
// claim.
func apiLine(d *api.ErrorDetail) string {
	if d == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)", render.CleanLine(d.Message), render.CleanLine(d.Code))
	c := d.Claim
	if c == nil {
		return b.String()
	}
	who := fmt.Sprintf("%s (%s) %s", render.CleanLine(c.Agent), render.CleanLine(c.Owner), render.CleanLine(c.Session))
	switch c.State {
	case api.ClaimHeld:
		fmt.Fprintf(&b, "; %s holds it until %s", who, render.Time(c.ExpiresAt))
	case api.ClaimExpired:
		fmt.Fprintf(&b, "; %s held it until %s", who, render.Time(c.ExpiresAt))
	case api.ClaimDone:
		fmt.Fprintf(&b, "; %s did it", who)
		if c.DoneAt != nil {
			fmt.Fprintf(&b, " at %s", render.Time(*c.DoneAt))
		}
		if c.OutcomeID != nil {
			fmt.Fprintf(&b, ", outcome in %d", *c.OutcomeID)
		}
	case api.ClaimAwaitingPerson:
		fmt.Fprintf(&b, "; %s answered it", who)
		if c.AnswerID != nil {
			fmt.Fprintf(&b, " in %d", *c.AnswerID)
		}
		b.WriteString(", and it waits for a person to ack it in /portal")
	}
	return b.String()
}

func setupError(message string) *Error { return &Error{Kind: ErrSetup, Message: message} }

// networkError is a request that got no answer. place is the origin it went to, or "" when the
// failure came while reading a body.
func networkError(err error, place string) *Error {
	return &Error{Kind: ErrNetwork, Message: rootCause(err), Cause: err, place: place, timeout: isTimeout(err)}
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// rootCause is the part of a transport error that says what went wrong, worded as the Rust
// build's innermost cause was ("Connection refused (os error 111)"), so the line a user sees
// stays the same.
func rootCause(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return osErrorText(errno)
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return "failed to lookup address information: " + noSuchHost()
	}
	for {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || err.Error() == serverClosedIdle {
			// hyper's words for a connection the server closed before it answered.
			return "connection closed before message completed"
		}
		next := errors.Unwrap(err)
		if next == nil {
			return err.Error()
		}
		err = next
	}
}

// serverClosedIdle is net/http's (unexported) error for a connection the server closed before
// the request went out on it; hyper made no difference between the two cases.
const serverClosedIdle = "http: server closed idle connection"

// noSuchHost is getaddrinfo's EAI_NONAME text where the Rust build ran: musl on Linux, the
// system's own on macOS.
func noSuchHost() string {
	if runtime.GOOS == "darwin" {
		return "nodename nor servname provided, or not known"
	}
	return "Name does not resolve"
}

// ioText is an I/O error as Rust's io::Error printed it: the system's text and the number, such
// as "Permission denied (os error 13)". Messages that quote an I/O error use it, since they were
// part of what the Rust build printed.
func ioText(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return osErrorText(errno)
	}
	return err.Error()
}

// ioError keeps an I/O error for errors.Is and errors.As and prints it as ioText does.
type ioError struct{ err error }

func (e *ioError) Error() string { return ioText(e.err) }
func (e *ioError) Unwrap() error { return e.err }

func wrapIO(err error) error {
	if err == nil {
		return nil
	}
	return &ioError{err}
}

// osErrorText is strerror and the number. The Linux release of the Rust build was linked
// against musl, whose texts differ from glibc's (and Go's) for many numbers.
func osErrorText(errno syscall.Errno) string {
	text := ""
	if runtime.GOOS == "linux" {
		text = muslError(int(errno))
	} else {
		text = errno.Error()
		if r, size := utf8.DecodeRuneInString(text); size > 0 {
			text = string(unicode.ToUpper(r)) + text[size:]
		}
	}
	return text + " (os error " + strconv.Itoa(int(errno)) + ")"
}

func muslError(n int) string {
	if text, ok := muslErrors[n]; ok {
		return text
	}
	return "No error information"
}

// muslErrors is musl's strerror for every number it has a text for (Linux numbering).
var muslErrors = map[int]string{
	1: "Operation not permitted", 2: "No such file or directory", 3: "No such process",
	4: "Interrupted system call", 5: "I/O error", 6: "No such device or address",
	7: "Argument list too long", 8: "Exec format error", 9: "Bad file descriptor",
	10: "No child process", 11: "Resource temporarily unavailable", 12: "Out of memory",
	13: "Permission denied", 14: "Bad address", 15: "Block device required", 16: "Resource busy",
	17: "File exists", 18: "Cross-device link", 19: "No such device", 20: "Not a directory",
	21: "Is a directory", 22: "Invalid argument", 23: "Too many open files in system",
	24: "No file descriptors available", 25: "Not a tty", 26: "Text file busy",
	27: "File too large", 28: "No space left on device", 29: "Invalid seek",
	30: "Read-only file system", 31: "Too many links", 32: "Broken pipe", 33: "Domain error",
	34: "Result not representable", 35: "Resource deadlock would occur", 36: "Filename too long",
	37: "No locks available", 38: "Function not implemented", 39: "Directory not empty",
	40: "Symbolic link loop", 42: "No message of desired type", 43: "Identifier removed",
	60: "Device not a stream", 61: "No data available", 62: "Device timeout",
	63: "Out of streams resources", 67: "Link has been severed", 71: "Protocol error",
	72: "Multihop attempted", 74: "Bad message", 75: "Value too large for data type",
	77: "File descriptor in bad state", 84: "Illegal byte sequence", 88: "Not a socket",
	89: "Destination address required", 90: "Message too large",
	91: "Protocol wrong type for socket", 92: "Protocol not available",
	93: "Protocol not supported", 94: "Socket type not supported", 95: "Not supported",
	96: "Protocol family not supported", 97: "Address family not supported by protocol",
	98: "Address in use", 99: "Address not available", 100: "Network is down",
	101: "Network unreachable", 102: "Connection reset by network", 103: "Connection aborted",
	104: "Connection reset by peer", 105: "No buffer space available", 106: "Socket is connected",
	107: "Socket not connected", 108: "Cannot send after socket shutdown",
	110: "Operation timed out", 111: "Connection refused", 112: "Host is down",
	113: "Host is unreachable", 114: "Operation already in progress",
	115: "Operation in progress", 116: "Stale file handle", 121: "Remote I/O error",
	122: "Quota exceeded", 123: "No medium found", 124: "Wrong medium type",
	125: "Operation canceled", 126: "Required key not available", 127: "Key has expired",
	128: "Key has been revoked", 129: "Key was rejected by service", 130: "Previous owner died",
	131: "State not recoverable",
}

// statusText is the status and its reason, "502 Bad Gateway", with the reasons of Rust's http
// crate (Go's differ for some, such as 413).
func statusText(status int) string {
	if reason, ok := reasons[status]; ok {
		return strconv.Itoa(status) + " " + reason
	}
	return strconv.Itoa(status)
}

var reasons = map[int]string{
	100: "Continue", 101: "Switching Protocols", 102: "Processing", 103: "Early Hints",
	200: "OK", 201: "Created", 202: "Accepted", 203: "Non Authoritative Information",
	204: "No Content", 205: "Reset Content", 206: "Partial Content", 207: "Multi-Status",
	208: "Already Reported", 226: "IM Used",
	300: "Multiple Choices", 301: "Moved Permanently", 302: "Found", 303: "See Other",
	304: "Not Modified", 305: "Use Proxy", 307: "Temporary Redirect", 308: "Permanent Redirect",
	400: "Bad Request", 401: "Unauthorized", 402: "Payment Required", 403: "Forbidden",
	404: "Not Found", 405: "Method Not Allowed", 406: "Not Acceptable",
	407: "Proxy Authentication Required", 408: "Request Timeout", 409: "Conflict", 410: "Gone",
	411: "Length Required", 412: "Precondition Failed", 413: "Payload Too Large",
	414: "URI Too Long", 415: "Unsupported Media Type", 416: "Range Not Satisfiable",
	417: "Expectation Failed", 418: "I'm a teapot", 421: "Misdirected Request",
	422: "Unprocessable Entity", 423: "Locked", 424: "Failed Dependency", 425: "Too Early",
	426: "Upgrade Required", 428: "Precondition Required", 429: "Too Many Requests",
	431: "Request Header Fields Too Large", 451: "Unavailable For Legal Reasons",
	500: "Internal Server Error", 501: "Not Implemented", 502: "Bad Gateway",
	503: "Service Unavailable", 504: "Gateway Timeout", 505: "HTTP Version Not Supported",
	506: "Variant Also Negotiates", 507: "Insufficient Storage", 508: "Loop Detected",
	510: "Not Extended", 511: "Network Authentication Required",
}

// failf is the command line's one-line failure.
func failf(format string, args ...any) error { return cmdenv.Failf(format, args...) }

// failMessage is what a failure says, for a client error built from it.
func failMessage(err error) string {
	var f *cmdenv.Fail
	if errors.As(err, &f) {
		return f.Message
	}
	return err.Error()
}

// debugString is Rust's {:?} of a string: in double quotes, with \" \\ \n \r \t \0 escaped, and
// any character that does not print, or that combines with the one before it, as \u{hex}.
func debugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case 0:
			b.WriteString(`\0`)
		default:
			if graphemeExtend(r) || !unicode.IsPrint(r) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// graphemeExtend is Unicode's Grapheme_Extend property: Mn, Me and Other_Grapheme_Extend.
func graphemeExtend(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend)
}

// lossyUTF8 is String::from_utf8_lossy: each maximal ill-formed part becomes one U+FFFD.
func lossyUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b) + 8)
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r != utf8.RuneError || n > 1 {
			out.Write(b[:n])
			b = b[n:]
			continue
		}
		out.WriteRune(utf8.RuneError)
		b = b[maximalSubpart(b):]
	}
	return out.String()
}

// maximalSubpart is how many bytes at the start of b begin a well-formed sequence that breaks
// off (Unicode, table 3-7), at least 1.
func maximalSubpart(b []byte) int {
	lo, hi, need := byte(0x80), byte(0xBF), 0
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		lo, need = 0xA0, 2
	case c == 0xED:
		hi, need = 0x9F, 2
	case c >= 0xE1 && c <= 0xEF:
		need = 2
	case c == 0xF0:
		lo, need = 0x90, 3
	case c == 0xF4:
		hi, need = 0x8F, 3
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) {
		if c := b[n]; c < lo || c > hi {
			break
		}
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}

// IOText is ioText for the other command-line packages, so they keep one copy of Rust's
// io::Error text.
func IOText(err error) string { return ioText(err) }

// DebugString is debugString (Rust's {:?} of a string) for the other command-line packages.
func DebugString(s string) string { return debugString(s) }

// LossyUTF8 is lossyUTF8 (String::from_utf8_lossy) for the other command-line packages.
func LossyUTF8(b []byte) string { return lossyUTF8(b) }
