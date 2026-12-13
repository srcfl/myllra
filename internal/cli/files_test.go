package cli

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

// myllra file get writes a file under its own name here: never into another folder, never under
// a name that hides, and file-ID when nothing of the name is left.
func TestLocalFileNameStaysHere(t *testing.T) {
	for name, want := range map[string]string{
		"terms.pdf":              "terms.pdf",
		".profile":               "file-7",
		"folder/  .hidden":       "file-7",
		"../.config":             "file-7",
		"../../etc/passwd":       "passwd",
		`..\..\Windows\boot.ini`: "boot.ini",
		"/":                      "file-7",
		"..":                     "file-7",
		".":                      "file-7",
		"":                       "file-7",
		"  ":                     "file-7",
		"a/b/":                   "b",
		"résumé.txt":             "résumé.txt",
		"bad\x1b[2Jname.txt":     "badname.txt",
	} {
		if got := LocalFileName(name, 7); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

func TestGetVerifiesBeforeWriting(t *testing.T) {
	const body = "data\x00\xff"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	for _, test := range []struct {
		name   string
		digest string
	}{
		{"missing", ""},
		{"wrong", strings.Repeat("0", 64)},
		{"valid", sum},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/api/v1/files/7/content" {
					t.Errorf("path %s", req.URL.Path)
				}
				w.Header().Set("Content-Disposition", `attachment; filename=".profile"`)
				if test.digest != "" {
					w.Header().Set(api.FileSHA256Header, test.digest)
				}
				io.WriteString(w, body)
			}))
			defer srv.Close()
			r, out, _ := testRun(nil, true)
			r.URL, r.Key, r.Session = &srv.URL, ptr(testKey), ptr(testSession)
			get := func(path *string) error {
				out.Reset()
				_, err := File(t.Context(), r, FileArgs{Name: "get", ID: 7, Output: path})
				return err
			}
			if test.digest != sum {
				for _, path := range []*string{nil, ptr("copy"), ptr("-")} {
					if err := get(path); err == nil || !strings.Contains(err.Error(), "SHA-256") || out.Len() != 0 {
						t.Errorf("output length %d, error %v", out.Len(), err)
					}
				}
				if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
					t.Errorf("unexpected files: %v, %v", files, err)
				}
				return
			}
			if err := get(nil); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("{\"id\":7,\"path\":\"file-7\",\"sha256\":%q,\"size\":6}\n", sum)
			if out.String() != want {
				t.Errorf("summary %q", out)
			}
			if info, err := os.Stat("file-7"); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("file: %v, %v", info, err)
			}
			if err := get(nil); err == nil || !strings.Contains(err.Error(), "already") {
				t.Errorf("second get: %v", err)
			}
			if err := get(ptr("-")); err != nil || out.String() != body {
				t.Errorf("stdout: %v, %q", err, out)
			}
			if err := os.WriteFile("copy", []byte("previous contents"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("copy", 0o644); err != nil {
				t.Fatal(err)
			}
			r.JSON = false
			if err := get(ptr("copy")); err != nil || !strings.Contains(out.String(), "SHA-256 checked") {
				t.Errorf("save: %v, %q", err, out)
			}
			if info, err := os.Stat("copy"); err != nil {
				t.Fatal(err)
			} else if info.Mode().Perm() != 0o600 {
				t.Errorf("overwritten file mode %04o, want 0600", info.Mode().Perm())
			}
			if b, err := os.ReadFile("copy"); err != nil || string(b) != body {
				t.Errorf("file: %v, %q", err, b)
			}
		})
	}
}

func TestFailedDownloadKeepsTheOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "copy")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	partial := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := saveDownload(path, true, partial); err == nil {
		t.Fatal("expected a failed copy")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
		t.Errorf("old file: %q, %v", b, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Errorf("unexpected files: %v, %v", files, err)
	}
}

func TestUploadFromFileOrPipeSendsExactBytesAndDigest(t *testing.T) {
	const body = "a\x00b\n"
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []AttachArgs{{File: path}, {File: "-", Name: ptr("notes.txt")}} {
		tc.Channel = "test"
		f := fake.Start(t)
		f.Reply("POST", "/api/v1/channels/test/files", 201, api.AttachmentResponse{})
		r, _, _ := serverRun(t, f, nil)
		r.Stdin = strings.NewReader(body)
		if _, err := Attach(t.Context(), r, tc); err != nil {
			t.Fatal(err)
		}
		seen := f.Only(t)
		name, _ := seen.QueryValue("name")
		digest, _ := seen.QueryValue("sha256")
		if name != "notes.txt" || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) || seen.Body != body {
			t.Errorf("name %q, digest %q, body %q", name, digest, seen.Body)
		}
	}
}

func TestBadUploadInputFailsBeforeTheRequest(t *testing.T) {
	for _, tc := range []struct {
		file  string
		name  *string
		input io.Reader
		want  string
	}{
		{"-", nil, strings.NewReader("text"), "needs a name"},
		{"-", ptr("a"), strings.NewReader(""), "empty"},
		{"-", ptr("a"), iotest.ErrReader(io.ErrUnexpectedEOF), "could not read standard input"},
		{filepath.Join(t.TempDir(), "missing"), nil, nil, "could not read"},
	} {
		r, _, _ := testRun(tc.input, false)
		_, err := Attach(t.Context(), r, AttachArgs{Channel: "test", File: tc.file, Name: tc.name})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("wanted %q, got %v", tc.want, err)
		}
	}
}
