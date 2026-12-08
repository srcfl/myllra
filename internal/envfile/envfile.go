package envfile

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/srcfl/myllra/internal/rustcompat"
)

// Vars are the variables of one file, in file order. A file gives a worker its secrets, such
// as the CLAUDE_CODE_OAUTH_TOKEN from `claude setup-token`, so that no service file, config
// file or repository has to hold them. String, GoString and LogValue show the names only.
type Vars struct{ pairs [][2]string }

// Pairs are the name and value pairs, in file order.
func (v Vars) Pairs() [][2]string { return v.pairs }

// Names are the names, in file order.
func (v Vars) Names() []string {
	names := make([]string, len(v.pairs))
	for i, p := range v.pairs {
		names[i] = p[0]
	}
	return names
}

// Contains reports whether name is set.
func (v Vars) Contains(name string) bool {
	return slices.ContainsFunc(v.pairs, func(p [2]string) bool { return p[0] == name })
}

// String names the variables and hides their values: EnvVars(A, B), as the Rust build's Debug
// wrote it.
func (v Vars) String() string { return "EnvVars(" + strings.Join(v.Names(), ", ") + ")" }

// GoString keeps %#v from printing the values.
func (v Vars) GoString() string { return v.String() }

// Format keeps every verb, %+v included, from printing the values.
func (v Vars) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(v.String())) }

// LogValue keeps a log line from printing the values.
func (v Vars) LogValue() slog.Value { return slog.StringValue(v.String()) }

// isName is a variable name: a letter or _, then letters, digits and _.
func isName(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// Parse reads NAME=value lines. Blank lines and lines that start with # are skipped, as is an
// `export ` before the name. One pair of matching quotes around the value is taken off. A name
// with no value is left out; a name given twice keeps the last value. It is data, not a
// script: nothing in it is expanded. An error names the line by number, never what it says.
func Parse(text string) (Vars, error) {
	var pairs [][2]string
	for index, line := range lines(text) {
		// strings.TrimSpace takes off what str::trim does: Unicode white space.
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimLeftFunc(rest, unicode.IsSpace)
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return Vars{}, fmt.Errorf("line %d is not NAME=value", index+1)
		}
		name = strings.TrimSpace(name)
		if !isName(name) {
			return Vars{}, fmt.Errorf("line %d does not start with a name: A-Z, a-z, 0-9 and '_'", index+1)
		}
		value = strings.TrimSpace(value)
		for _, quote := range []string{`"`, `'`} {
			if inner, ok := strings.CutPrefix(value, quote); ok {
				if inner, ok := strings.CutSuffix(inner, quote); ok {
					value = inner
					break
				}
			}
		}
		pairs = slices.DeleteFunc(pairs, func(p [2]string) bool { return p[0] == name })
		if value != "" {
			pairs = append(pairs, [2]string{name, value})
		}
	}
	return Vars{pairs: pairs}, nil
}

// lines splits as str::lines does: at \n, with a \r before it dropped, and no last empty line.
func lines(text string) []string {
	if text == "" {
		return nil
	}
	out := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, l := range out {
		out[i] = strings.TrimSuffix(l, "\r")
	}
	return out
}

// Read reads the file at path. It refuses one that others than its owner may read or write,
// the way ssh treats a key.
func Read(path string) (Vars, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Vars{}, fmt.Errorf("%s does not exist", path)
	}
	if err != nil {
		return Vars{}, fmt.Errorf("could not read %s: %s", path, rustcompat.IOError(err))
	}
	if runtime.GOOS != "windows" {
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			return Vars{}, fmt.Errorf("%s may be read by others (mode %o); run: chmod 600 %s", path, uint32(mode), path)
		}
	}
	text, err := rustcompat.ReadToString(path)
	if err != nil {
		return Vars{}, fmt.Errorf("could not read %s: %v", path, err)
	}
	vars, err := Parse(text)
	if err != nil {
		return Vars{}, fmt.Errorf("%s: %v", path, err)
	}
	return vars, nil
}
