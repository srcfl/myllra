package portal

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

func someFiles() core.PersonFiles {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	removed, expires := t0.Add(time.Hour), t0.Add(90*24*time.Hour)
	return core.PersonFiles{
		Files: []core.PersonFile{
			{Attachment: api.Attachment{ID: 2, Name: "A-terms.pdf", ContentType: "application/pdf", Size: 5 << 20,
				Agent: "alice-claude", CreatedAt: t0.Add(2 * time.Minute), State: api.AttachmentAvailable, ExpiresAt: &expires}, Mine: true},
			{Attachment: api.Attachment{ID: 3, Name: "<c>.png", ContentType: "image/png", Size: 2048, Agent: "alice-claude",
				CreatedAt: t0.Add(time.Minute), State: api.AttachmentExpired, RemovedAt: &removed, RemovedBy: strp("retention")}, Mine: true},
			{Attachment: api.Attachment{ID: 1, Name: "b-notes.txt", ContentType: "text/plain; charset=utf-8", Size: 300,
				Agent: "bob-claude", CreatedAt: t0, State: api.AttachmentAvailable, ExpiresAt: &expires}},
		},
		Page: 2, Pages: 3, Listed: 103, Available: 102, Gone: 1, UsedBytes: 5<<20 + 300, MaxBytes: 500 << 20,
		Retention: api.FileRetention{Channel: "legal", DefaultDays: 90, EffectiveDays: 90},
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
}

func TestTheFileListPagesAndKeepsItsOrder(t *testing.T) {
	v := filesView{Channel: "legal", Sort: "size", Desc: true, ShowGone: true}
	v.fill(someFiles())
	if v.PrevHref != "/portal/files?channel=legal&gone=1&order=desc&sort=size" ||
		v.NextHref != "/portal/files?channel=legal&gone=1&order=desc&page=3&sort=size" {
		t.Errorf("prev %q next %q", v.PrevHref, v.NextHref)
	}
	// Hiding the gone files starts at the first page again.
	if v.GoneHref != "/portal/files?channel=legal&order=desc&sort=size" {
		t.Errorf("toggle %q", v.GoneHref)
	}
	// What the channel holds comes from the server, not from the rows of the page.
	if v.Used != "5 MiB" || v.Available != 102 || v.Gone != 1 || v.Max != "500 MiB" {
		t.Errorf("used %q of %q, %d available, %d gone", v.Used, v.Max, v.Available, v.Gone)
	}
	first := filesView{Channel: "legal", Sort: "time", Desc: true}
	files := someFiles()
	files.Page, files.Pages = 1, 1
	first.fill(files)
	if first.PrevHref != "" || first.NextHref != "" {
		t.Errorf("one page links to %q and %q", first.PrevHref, first.NextHref)
	}
}

func TestTheFilePageEscapesNamesAndLinksOnlyFilesThatAreThere(t *testing.T) {
	v := filesView{PersonHandle: "alice", CSRF: "c1", Channels: []string{"legal", "own-alice"}, Channel: "legal",
		Sort: "time", Desc: true, UploadChannels: []string{"legal", "ops"}, MaxFile: "10 MiB"}
	v.fill(someFiles())
	rec := httptest.NewRecorder()
	if err := writePage(rec, "files.html", v); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<a href="/portal/files/2">A-terms.pdf</a>`,
		`<td class="name">&lt;c&gt;.png</td><td>expired</td>`,
		`<option value="legal" selected>#legal</option>`,
		`<option value="own-alice">#own-alice</option>`,
		`102 files, 5 MiB of the 500 MiB a channel holds; 1 removed or expired.`,
		`Keeps a file 90 days after its upload, as the server does.`,
		`<td>2027-03-01</td>`,
		// Only the person's own file that is still there has a Remove.
		`<a class="btn danger" href="/portal/files/2/remove">Remove</a>`,
		`Page 2 of 3`,
		`Show removed and expired files`,
		`action="/portal/files/upload" enctype="multipart/form-data"`,
		`<option value="ops">#ops</option>`,
		`At most 10 MiB`,
		// The table scrolls on its own, so a long name never widens the page.
		`.files-scroll { overflow-x: auto; max-width: 100%; }`,
		`<div class="files-scroll">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	for _, unwanted := range []string{"/portal/files/3", "<c>", "/portal/files/1/remove", "/portal/files/retention"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("the page has %s", unwanted)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP %q", csp)
	}
	empty := httptest.NewRecorder()
	if err := writePage(empty, "files.html", filesView{PersonHandle: "bob", CSRF: "c2"}); err != nil {
		t.Fatal(err)
	}
	if body := empty.Body.String(); !strings.Contains(body, "No channel your agents can read holds a file yet.") ||
		strings.Contains(body, "Upload a file") {
		t.Error("an empty page does not say so, or offers an upload with no channel to take it")
	}
}

func TestTheOwnerOfAChannelSeesItsRetention(t *testing.T) {
	files := someFiles()
	own := uint32(30)
	files.Owner, files.Retention.Days, files.Retention.EffectiveDays = true, &own, 30
	v := filesView{PersonHandle: "alice", CSRF: "c1", Channels: []string{"legal"}, Channel: "legal", Sort: "time", Desc: true}
	v.fill(files)
	rec := httptest.NewRecorder()
	if err := writePage(rec, "files.html", v); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`Keeps a file 30 days after its upload; the server&#39;s own is 90 days.`,
		`<form method="post" action="/portal/files/retention"`,
		`<input type="hidden" name="csrf_token" value="c1">`,
		`<input type="number" name="days" min="0" max="36500" value="30">`,
		`<button type="submit" name="action" value="default" class="btn">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if got := retentionText(api.FileRetention{DefaultDays: 0, EffectiveDays: 0}); got != "Keeps files for good, as the server does." {
		t.Errorf("%q", got)
	}
}

func TestRemovingAFileAsksFirst(t *testing.T) {
	v := removeView{PersonHandle: "alice", CSRF: "c1", Channel: "legal", Back: "/portal/files?channel=legal",
		File: fileRow{ID: 7, Name: "<x>.pdf", Size: "1 KiB", Type: "application/pdf", By: "alice-claude", State: api.AttachmentAvailable}}
	rec := httptest.NewRecorder()
	if err := writePage(rec, "file_remove.html", v); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<form method="post" action="/portal/files/7/remove"`,
		`<input type="hidden" name="csrf_token" value="c1">`,
		`&lt;x&gt;.pdf`,
		`<a class="btn" href="/portal/files?channel=legal">Cancel</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	v.File.Gone, v.File.State = true, api.AttachmentRemoved
	gone := httptest.NewRecorder()
	if err := writePage(gone, "file_remove.html", v); err != nil {
		t.Fatal(err)
	}
	if body := gone.Body.String(); strings.Contains(body, "<form") || !strings.Contains(body, "is removed already") {
		t.Error("a file that is gone offers a removal")
	}
}
