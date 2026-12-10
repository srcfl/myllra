package cli

import "testing"

// myllra file get writes a file under its own name here: never into another folder, never under
// a name that hides, and file-ID when nothing of the name is left.
func TestLocalFileNameStaysHere(t *testing.T) {
	for name, want := range map[string]string{
		"terms.pdf":              "terms.pdf",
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
