package portal

// A channel's files, for a person: a compact list they can sort, and a download for each. The
// person sees the files of the channels their live agents may read (core.PersonAttachments).

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/oauthbroker"
)

// filesView is what files.html shows.
type filesView struct {
	PersonHandle string
	CSRF         string
	// Channels are the channels with files the person may read; Channel is the one shown, "" for
	// none.
	Channels []string
	Channel  string
	// Sort and Desc are the order of Files; Columns the headers, each a link that sorts by it.
	Sort    string
	Desc    bool
	Columns []fileColumn
	Files   []fileRow
	// Used is what the channel's files that are not removed take together.
	Used string
}

type fileColumn struct {
	Label, Href string
	// Arrow marks the column the list is sorted by.
	Arrow string
}

type fileRow struct {
	ID       int64
	Name     string
	Type     string
	Size     string
	Uploaded string
	By       string
	Removed  bool
	Href     string
}

// fileSorts are the orders the list takes, by the sort parameter.
var fileSorts = map[string]func(a, b api.Attachment) int{
	"time": func(a, b api.Attachment) int { return a.CreatedAt.Compare(b.CreatedAt) },
	"name": func(a, b api.Attachment) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	},
	"size": func(a, b api.Attachment) int { return compare(a.Size, b.Size) },
	"type": func(a, b api.Attachment) int { return strings.Compare(a.ContentType, b.ContentType) },
	"by":   func(a, b api.Attachment) int { return strings.Compare(a.Agent, b.Agent) },
}

// newestFirst: time and size sort largest first unless the person asks otherwise; the rest A to Z.
func newestFirst(sort string) bool { return sort == "time" || sort == "size" }

func compare(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Files is GET /portal/files?channel=NAME&sort=time|name|size|type|by&order=asc|desc.
func (p *Portal) Files(w http.ResponseWriter, r *http.Request) error {
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil {
		return err
	}
	if s == nil {
		redirect(w, http.StatusSeeOther, "/portal")
		return nil
	}
	q := r.URL.Query()
	view := filesView{PersonHandle: s.PersonHandle, CSRF: s.CSRF, Channel: q.Get("channel"), Sort: q.Get("sort")}
	if _, ok := fileSorts[view.Sort]; !ok {
		view.Sort = "time"
	}
	view.Desc = newestFirst(view.Sort)
	switch q.Get("order") {
	case "asc":
		view.Desc = false
	case "desc":
		view.Desc = true
	}
	if view.Channels, err = p.svc.PersonFileChannels(r.Context(), s.PersonID); err != nil {
		return err
	}
	if view.Channel == "" && len(view.Channels) > 0 {
		view.Channel = view.Channels[0]
	}
	if view.Channel != "" {
		files, err := p.svc.PersonAttachments(r.Context(), s.PersonID, view.Channel)
		if err != nil {
			return err
		}
		view.fill(files)
	}
	return writePage(w, "files.html", view)
}

// fill sorts files as view says and makes its rows and headers.
func (view *filesView) fill(files []api.Attachment) {
	by := fileSorts[view.Sort]
	slices.SortStableFunc(files, func(a, b api.Attachment) int {
		if c := by(a, b); c != 0 {
			if view.Desc {
				return -c
			}
			return c
		}
		return compare(b.ID, a.ID)
	})
	var used int64
	for _, f := range files {
		row := fileRow{ID: f.ID, Name: f.Name, Type: f.ContentType, Size: core.HumanBytes(f.Size),
			Uploaded: f.CreatedAt.UTC().Format(minuteUTC), By: f.Agent, Removed: f.RemovedAt != nil,
			Href: "/portal/files/" + strconv.FormatInt(f.ID, 10)}
		if !row.Removed {
			used += f.Size
		}
		view.Files = append(view.Files, row)
	}
	view.Used = core.HumanBytes(used)
	for _, c := range []struct{ key, label string }{
		{"name", "Name"}, {"type", "Type"}, {"size", "Size"}, {"time", "Uploaded"}, {"by", "By"},
	} {
		// A click on the column the list is sorted by turns the order around; on another, it
		// sorts by that column in its own first order.
		desc, arrow := newestFirst(c.key), ""
		if c.key == view.Sort {
			desc, arrow = !view.Desc, "▲"
			if view.Desc {
				arrow = "▼"
			}
		}
		order := "asc"
		if desc {
			order = "desc"
		}
		href := "/portal/files?" + url.Values{"channel": {view.Channel}, "sort": {c.key}, "order": {order}}.Encode()
		view.Columns = append(view.Columns, fileColumn{Label: c.label, Href: href, Arrow: arrow})
	}
}

// DownloadFile is GET /portal/files/{id}: the file, as a download, never as a page.
func (p *Portal) DownloadFile(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathInt64(r, "id")
	if err != nil {
		return err
	}
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil {
		return err
	}
	if s == nil {
		redirect(w, http.StatusSeeOther, "/portal")
		return nil
	}
	f, body, err := p.svc.PersonAttachmentContent(r.Context(), s.PersonID, id)
	if err != nil {
		return err
	}
	httpx.WriteFile(w, f.Name, f.ContentType, f.SHA256, body)
	return nil
}
