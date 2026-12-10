package core

import (
	"net/http"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

func TestCleanAgentFields(t *testing.T) {
	got, err := CleanAgentFields(" eve-bot ", "", " claude ", " does things ")
	if err != nil {
		t.Fatal(err)
	}
	if want := (AgentFields{Handle: "eve-bot", Name: "eve-bot", Kind: "claude", Description: "does things"}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for name, c := range map[string][3]string{
		"no handle":        {"", "n", "k"},
		"capitals":         {"Eve", "n", "k"},
		"a long handle":    {strings.Repeat("a", 33), "n", "k"},
		"a long name":      {"eve", strings.Repeat("n", 101), "k"},
		"a long kind":      {"eve", "n", strings.Repeat("k", 41)},
		"a NUL in a name":  {"eve", "n\x00", "k"},
		"a NUL in a kind":  {"eve", "n", "k\x00"},
		"a dash to start":  {"-eve", "n", "k"},
		"a space inside":   {"e ve", "n", "k"},
		"an underscore":    {"e_ve", "n", "k"},
		"a non-ASCII char": {"evé", "n", "k"},
	} {
		_, err := CleanAgentFields(c[0], c[1], c[2], "")
		var e *apierr.Error
		if !asAPIError(err, &e) || e.Status != http.StatusBadRequest {
			t.Errorf("%s: %v, want a 400", name, err)
		}
	}
}

func asAPIError(err error, target **apierr.Error) bool {
	e, ok := err.(*apierr.Error)
	if ok {
		*target = e
	}
	return ok
}
