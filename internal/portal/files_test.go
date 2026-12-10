package portal

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

func someFiles() []api.Attachment {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	removed := t0.Add(time.Hour)
	return []api.Attachment{
		{ID: 1, Name: "b-notes.txt", ContentType: "text/plain; charset=utf-8", Size: 300, Agent: "bob-claude", CreatedAt: t0},
		{ID: 2, Name: "A-terms.pdf", ContentType: "application/pdf", Size: 5 << 20, Agent: "alice-claude", CreatedAt: t0.Add(2 * time.Minute)},
		{ID: 3, Name: "<c>.png", ContentType: "image/png", Size: 2048, Agent: "alice-claude", CreatedAt: t0.Add(time.Minute),
			RemovedAt: &removed, RemovedBy: strp("alice")},
	}
}

func ids(v filesView) []int64 {
	var out []int64
	for _, f := range v.Files {
		out = append(out, f.ID)
	}
	return out
}

func TestTheFileListSortsByEachColumn(t *testing.T) {
	for _, c := range []struct {
		sort string
		desc bool
		want []int64
	}{
		{"time", true, []int64{2, 3, 1}},
		{"time", false, []int64{1, 3, 2}},
		{"name", false, []int64{3, 2, 1}},
		{"name", true, []int64{1, 2, 3}},
		{"size", true, []int64{2, 3, 1}},
		{"type", false, []int64{2, 3, 1}},
		{"by", false, []int64{3, 2, 1}},
	} {
		v := filesView{Channel: "legal", Sort: c.sort, Desc: c.desc}
		v.fill(someFiles())
		if got := ids(v); !slices.Equal(got, c.want) {
			t.Errorf("%s desc=%v: %v, want %v", c.sort, c.desc, got, c.want)
		}
	}
}

func TestTheFileListsHeadersSortAndTurnTheOrder(t *testing.T) {
	v := filesView{Channel: "a b&c", Sort: "name", Desc: false}
	v.fill(someFiles())
	got := map[string]fileColumn{}
	for _, c := range v.Columns {
		got[c.Label] = c
	}
	for label, want := range map[string]fileColumn{
		"Name":     {Href: "/portal/files?channel=a+b%26c&order=desc&sort=name", Arrow: "▲"},
		"Size":     {Href: "/portal/files?channel=a+b%26c&order=desc&sort=size"},
		"Uploaded": {Href: "/portal/files?channel=a+b%26c&order=desc&sort=time"},
		"Type":     {Href: "/portal/files?channel=a+b%26c&order=asc&sort=type"},
		"By":       {Href: "/portal/files?channel=a+b%26c&order=asc&sort=by"},
	} {
		if c := got[label]; c.Href != want.Href || c.Arrow != want.Arrow {
			t.Errorf("%s: %+v, want %+v", label, c, want)
		}
	}
	// The removed file counts for nothing in what the channel's files take.
	if v.Used != "5 MiB" {
		t.Errorf("used %q", v.Used)
	}
}

func TestTheFilePageEscapesNamesAndLinksOnlyFilesThatAreThere(t *testing.T) {
	v := filesView{PersonHandle: "alice", CSRF: "c1", Channels: []string{"legal", "own-alice"}, Channel: "legal", Sort: "time", Desc: true}
	v.fill(someFiles())
	rec := httptest.NewRecorder()
	if err := writePage(rec, "files.html", v); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<a href="/portal/files/2">A-terms.pdf</a>`,
		`<td class="name">&lt;c&gt;.png</td><td>removed</td>`,
		`<option value="legal" selected>#legal</option>`,
		`<option value="own-alice">#own-alice</option>`,
		`3 files, 5 MiB in all.`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(body, "/portal/files/3") || strings.Contains(body, "<c>") {
		t.Error("the removed file is a link, or a name is not escaped")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP %q", csp)
	}
	empty := httptest.NewRecorder()
	if err := writePage(empty, "files.html", filesView{PersonHandle: "bob", CSRF: "c2"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(empty.Body.String(), "No channel your agents can read holds a file yet.") {
		t.Error("an empty page does not say so")
	}
}
