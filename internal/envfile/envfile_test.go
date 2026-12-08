package envfile

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// lines_become_variables_and_comments_do_not
func TestLinesBecomeVariablesAndCommentsDoNot(t *testing.T) {
	vars, err := Parse("# a comment\n\nCLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-abc=def\n" +
		"export GH_TOKEN = \"gho_x y\"\nSINGLE='a\"b'\nEMPTY=\n# CLAUDE_X=no\n")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{"CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-abc=def"},
		{"GH_TOKEN", "gho_x y"},
		{"SINGLE", "a\"b"},
	}
	if !reflect.DeepEqual(vars.Pairs(), want) {
		t.Fatalf("%q", vars.Pairs())
	}
	if !vars.Contains("GH_TOKEN") || vars.Contains("EMPTY") {
		t.Fatal(vars)
	}
	// The last of two wins, and an empty one takes a name away.
	vars, err = Parse("A=1\nA=2\nB=1\nB=\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(vars.Pairs(), [][2]string{{"A", "2"}}) {
		t.Fatalf("%q", vars.Pairs())
	}
	// CRLF lines, white space around the name, and a lone quote that is no pair.
	vars, err = Parse("export   X =\t\"\r\n_y1=  'q'  \r\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(vars.Pairs(), [][2]string{{"X", "\""}, {"_y1", "q"}}) {
		t.Fatalf("%q", vars.Pairs())
	}
	if !reflect.DeepEqual(vars.Names(), []string{"X", "_y1"}) {
		t.Fatal(vars.Names())
	}
}

// a_bad_line_is_named_by_number_without_its_text
func TestABadLineIsNamedByNumberWithoutItsText(t *testing.T) {
	_, err := Parse("A=1\nsk-ant-secret\n")
	if err == nil || err.Error() != "line 2 is not NAME=value" {
		t.Fatal(err)
	}
	_, err = Parse("1BAD=sk-ant-secret")
	if err == nil || !strings.HasPrefix(err.Error(), "line 1 does not start with a name") {
		t.Fatal(err)
	}
	if err.Error() != "line 1 does not start with a name: A-Z, a-z, 0-9 and '_'" || strings.Contains(err.Error(), "sk-ant") {
		t.Fatal(err)
	}
	// export=x names a variable export, as it did; "export =x" names none.
	if vars, err := Parse("export=x"); err != nil || !vars.Contains("export") {
		t.Fatal(vars, err)
	}
	for _, bad := range []string{"=x", "A-B=x", "export =x", "É=x"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}

// debug_shows_names_and_never_values
func TestDebugShowsNamesAndNeverValues(t *testing.T) {
	vars, err := Parse("CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-secret\nB=2")
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		if got := fmt.Sprintf(verb, vars); got != "EnvVars(CLAUDE_CODE_OAUTH_TOKEN, B)" {
			t.Errorf("%s: %s", verb, got)
		}
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "env", vars)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "env", vars)
	if strings.Contains(buf.String(), "secret") || !strings.Contains(buf.String(), "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Fatal(buf.String())
	}
}

// only_a_file_its_owner_alone_may_read_is_read
func TestOnlyAFileItsOwnerAloneMayReadIsRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "keeper.env")

	_, err := Read(path)
	if err == nil || !strings.HasSuffix(err.Error(), "keeper.env does not exist") {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("TOKEN=sk-ant-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Read(path)
	if err == nil || err.Error() != path+" may be read by others (mode 644); run: chmod 600 "+path {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	vars, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(vars.Pairs(), [][2]string{{"TOKEN", "sk-ant-secret"}}) {
		t.Fatalf("%q", vars.Pairs())
	}

	// A bad line names the file and the line, not the secret.
	if err := os.WriteFile(path, []byte("sk-ant-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Read(path)
	if err == nil || err.Error() != path+": line 1 is not NAME=value" {
		t.Fatal(err)
	}
	// A file that is not UTF-8 reads as read_to_string said.
	if err := os.WriteFile(path, []byte{'A', '=', 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Read(path)
	if err == nil || err.Error() != "could not read "+path+": stream did not contain valid UTF-8" {
		t.Fatal(err)
	}
	// A folder in the way of the path is an I/O error with Rust's words.
	if runtime.GOOS == "linux" {
		_, err = Read(filepath.Join(path, "under"))
		if err == nil || err.Error() != "could not read "+filepath.Join(path, "under")+": Not a directory (os error 20)" {
			t.Fatal(err)
		}
	}
}
