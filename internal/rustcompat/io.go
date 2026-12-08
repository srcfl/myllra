package rustcompat

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// IOError is an I/O error as Rust's io::Error printed it: the system's text and the number, such
// as "Permission denied (os error 13)". The Linux release of the Rust build was linked against
// musl, whose texts differ from glibc's (and Go's) for many numbers. An error that carries no
// number prints as Go has it.
func IOError(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return OSError(errno)
	}
	// os/exec searches PATH itself and says so in its own words; Rust's spawn left that to
	// execvp, which fails with the number: ENOENT for a program that is not there, EACCES for one
	// that is not executable.
	if errors.Is(err, exec.ErrNotFound) {
		return OSError(syscall.ENOENT)
	}
	if notRun := (*exec.Error)(nil); errors.As(err, &notRun) && errors.Is(notRun.Err, fs.ErrPermission) {
		return OSError(syscall.EACCES)
	}
	return err.Error()
}

// OSError is strerror and the number, as io::Error::from_raw_os_error printed them.
func OSError(errno syscall.Errno) string {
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

// InvalidUTF8 is what read_to_string said of a file that is not UTF-8.
const InvalidUTF8 = "stream did not contain valid UTF-8"

// ReadToString is fs::read_to_string: the file's bytes, which must be UTF-8. Its error prints
// as Rust's did (IOError, or InvalidUTF8), and errors.Is still sees fs.ErrNotExist.
func ReadToString(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", &ioErr{err}
	}
	if !utf8.Valid(b) {
		return "", errors.New(InvalidUTF8)
	}
	return string(b), nil
}

// ioErr keeps an I/O error for errors.Is and errors.As and prints it as IOError does.
type ioErr struct{ err error }

func (e *ioErr) Error() string { return IOError(e.err) }
func (e *ioErr) Unwrap() error { return e.err }

// WrapIO makes err print as IOError does; nil stays nil.
func WrapIO(err error) error {
	if err == nil {
		return nil
	}
	return &ioErr{err}
}

// CreateDirAll is fs::create_dir_all (or DirBuilder with a mode): it makes path and every
// missing folder above it. Unlike os.MkdirAll it tries mkdir first, so a file in the way reads
// "File exists", as it did. Its error prints as IOError does.
func CreateDirAll(path string, perm fs.FileMode) error {
	return WrapIO(createDirAll(path, perm))
}

func createDirAll(path string, perm fs.FileMode) error {
	if path == "" {
		return nil
	}
	err := os.Mkdir(path, perm)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		if isDir(path) {
			return nil
		}
		return err
	}
	parent, ok := Parent(path)
	if !ok {
		return errors.New("failed to create whole tree")
	}
	if err := createDirAll(parent, perm); err != nil {
		return err
	}
	if err := os.Mkdir(path, perm); err != nil && !isDir(path) {
		return err
	}
	return nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Parent is Path::parent: path without its last part, "" for a relative path of one part, and
// false for "/" and "". Trailing slashes and "." parts do not count as parts.
func Parent(path string) (string, bool) {
	trimmed := strings.TrimRight(path, "/")
	for strings.HasSuffix(trimmed, "/.") {
		trimmed = strings.TrimRight(strings.TrimSuffix(trimmed, "/."), "/")
	}
	if trimmed == "" || trimmed == "." {
		// "/" (or "///") has no parent; neither has "" or ".".
		if trimmed == "." {
			return "", true
		}
		return "", false
	}
	i := strings.LastIndexByte(trimmed, '/')
	if i < 0 {
		return "", true
	}
	dir := strings.TrimRight(trimmed[:i], "/")
	if dir == "" {
		return "/", true
	}
	return dir, true
}

// JoinPath joins as PathBuf::push does: a part that starts with / replaces what came before,
// any other gets a / in front unless the left side ends in one or is empty, and nothing is
// cleaned. filepath.Join cleans, which would change the paths the Rust build printed.
func JoinPath(base string, parts ...string) string {
	for _, p := range parts {
		switch {
		case strings.HasPrefix(p, "/") || base == "":
			base = p
		case strings.HasSuffix(base, "/"):
			base += p
		default:
			base += "/" + p
		}
	}
	return base
}
