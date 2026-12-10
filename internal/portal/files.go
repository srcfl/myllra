package portal

// A channel's files, for a person: a compact list, sorted and paged by the server, with a
// download for each; a form to upload one; a confirmed removal of a file the person uploaded; and,
// for the person who owns the channel, how long it keeps files. The person sees the files of the
// channels their live agents may read (core.PersonAttachments). SPEC.md, "Attachments".

import (
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/oauthbroker"
)

// filesView is what files.html shows.
type filesView struct {
	PersonHandle string
	CSRF         string
	// Done says what the person just did, after a redirect.
	Done string
	// Channels are the channels with files the person may read; Channel is the one shown, "" for
	// none. UploadChannels are those they may upload into, and MaxFile the largest file.
	Channels       []string
	Channel        string
	UploadChannels []string
	MaxFile        string
	// Sort and Desc are the order of Files; Columns the headers, each a link that sorts by it.
	Sort    string
	Desc    bool
	Columns []fileColumn
	Files   []fileRow
	// ShowGone lists removed and expired files too; GoneHref turns that around.
	ShowGone bool
	GoneHref string
	// Page of Pages, with links to the pages before and after ("" on the first and last).
	Page, Pages        int
	PrevHref, NextHref string
	// Available and Gone count the channel's files; Used is what the available ones take
	// together, of Max.
	Available, Gone int64
	Used, Max       string
	// Retention says how long the channel keeps files. Owner: the person may change it; Days is
	// the channel's own number of days, "" when it takes the server's DefaultDays.
	Retention   string
	Owner       bool
	Days        string
	DefaultDays uint32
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
	// State is the file's state; Gone is true unless it is available.
	State string
	Gone  bool
	// Expires is when an available file expires, "" when its channel keeps files for good.
	Expires string
	Href    string
	// RemoveHref is the confirmation page, for a file the person may remove; "" otherwise.
	RemoveHref string
}

// fileSorts are the columns the list sorts by, as core.PersonAttachments takes them.
var fileSorts = map[string]bool{"time": true, "name": true, "size": true, "type": true, "by": true}

// newestFirst: time and size sort largest first unless the person asks otherwise; the rest A to Z.
func newestFirst(sort string) bool { return sort == "time" || sort == "size" }

// doneText is what the list says after an action, by the done parameter.
var doneText = map[string]string{
	"uploaded":  "The file was uploaded.",
	"removed":   "The file was removed; its bytes are gone.",
	"retention": "The channel's file retention was changed.",
}

// filesQuery is the list's parameters, as a query string.
type filesQuery struct {
	channel, sort string
	desc, gone    bool
	page          int
}

func (q filesQuery) href() string {
	v := url.Values{"channel": {q.channel}, "sort": {q.sort}, "order": {"asc"}}
	if q.desc {
		v.Set("order", "desc")
	}
	if q.gone {
		v.Set("gone", "1")
	}
	if q.page > 1 {
		v.Set("page", strconv.Itoa(q.page))
	}
	return "/portal/files?" + v.Encode()
}

// Files is GET /portal/files?channel=NAME&sort=time|name|size|type|by&order=asc|desc&page=N&gone=1.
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
	view := filesView{PersonHandle: s.PersonHandle, CSRF: s.CSRF, Channel: q.Get("channel"), Sort: q.Get("sort"),
		Done: doneText[q.Get("done")], ShowGone: q.Get("gone") == "1", MaxFile: core.HumanBytes(p.svc.AttachmentMaxBytes())}
	if !fileSorts[view.Sort] {
		view.Sort = "time"
	}
	view.Desc = newestFirst(view.Sort)
	switch q.Get("order") {
	case "asc":
		view.Desc = false
	case "desc":
		view.Desc = true
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if view.Channels, err = p.svc.PersonFileChannels(r.Context(), s.PersonID); err != nil {
		return err
	}
	if view.UploadChannels, err = p.svc.PersonUploadChannels(r.Context(), s.PersonID); err != nil {
		return err
	}
	if view.Channel == "" && len(view.Channels) > 0 {
		view.Channel = view.Channels[0]
	}
	if view.Channel != "" {
		files, err := p.svc.PersonAttachments(r.Context(), s.PersonID, core.PersonFilesQuery{
			Channel: view.Channel, Sort: view.Sort, Desc: view.Desc, Page: page, Gone: view.ShowGone,
		})
		if err != nil {
			return err
		}
		view.fill(files)
	}
	return writePage(w, "files.html", view)
}

// fill makes view's rows, headers and page links from one page of files.
func (view *filesView) fill(files core.PersonFiles) {
	for _, f := range files.Files {
		row := fileRow{ID: f.ID, Name: f.Name, Type: f.ContentType, Size: core.HumanBytes(f.Size),
			Uploaded: f.CreatedAt.UTC().Format(minuteUTC), By: f.Agent, State: f.State,
			Gone: f.State != api.AttachmentAvailable, Href: "/portal/files/" + strconv.FormatInt(f.ID, 10)}
		if f.ExpiresAt != nil && !row.Gone {
			row.Expires = f.ExpiresAt.UTC().Format(day)
		}
		if f.Mine && !row.Gone {
			row.RemoveHref = row.Href + "/remove"
		}
		view.Files = append(view.Files, row)
	}
	view.Available, view.Gone = files.Available, files.Gone
	view.Used, view.Max = core.HumanBytes(files.UsedBytes), core.HumanBytes(files.MaxBytes)
	view.Page, view.Pages = files.Page, files.Pages
	view.Retention = retentionText(files.Retention)
	view.Owner, view.DefaultDays = files.Owner, files.Retention.DefaultDays
	if files.Retention.Days != nil {
		view.Days = strconv.FormatUint(uint64(*files.Retention.Days), 10)
	}
	here := filesQuery{channel: view.Channel, sort: view.Sort, desc: view.Desc, gone: view.ShowGone, page: view.Page}
	if view.Page > 1 {
		prev := here
		prev.page--
		view.PrevHref = prev.href()
	}
	if view.Page < view.Pages {
		next := here
		next.page++
		view.NextHref = next.href()
	}
	toggle := here
	toggle.gone, toggle.page = !view.ShowGone, 1
	view.GoneHref = toggle.href()
	for _, c := range []struct{ key, label string }{
		{"name", "Name"}, {"type", "Type"}, {"size", "Size"}, {"time", "Uploaded"}, {"by", "By"},
	} {
		// A click on the column the list is sorted by turns the order around; on another, it
		// sorts by that column in its own first order. Either starts at the first page.
		col := filesQuery{channel: view.Channel, sort: c.key, desc: newestFirst(c.key), gone: view.ShowGone}
		arrow := ""
		if c.key == view.Sort {
			col.desc, arrow = !view.Desc, "▲"
			if view.Desc {
				arrow = "▼"
			}
		}
		view.Columns = append(view.Columns, fileColumn{Label: c.label, Href: col.href(), Arrow: arrow})
	}
}

// retentionText says how long a channel keeps its files.
func retentionText(r api.FileRetention) string {
	text := "Keeps files for good"
	if r.EffectiveDays > 0 {
		text = fmt.Sprintf("Keeps a file %d days after its upload", r.EffectiveDays)
	}
	if r.Days == nil {
		return text + ", as the server does."
	}
	return text + "; the server's own is " + daysText(r.DefaultDays) + "."
}

func daysText(days uint32) string {
	if days == 0 {
		return "for good"
	}
	return fmt.Sprintf("%d days", days)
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

// removeView is what file_remove.html shows: the file, and a form that removes it.
type removeView struct {
	PersonHandle string
	CSRF         string
	File         fileRow
	Channel      string
	Back         string
}

// ConfirmRemoveFile is GET /portal/files/{id}/remove: asks the person whether to remove a file
// they uploaded. Nothing changes until they send the form it shows.
func (p *Portal) ConfirmRemoveFile(w http.ResponseWriter, r *http.Request) error {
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
	f, err := p.svc.PersonAttachment(r.Context(), s.PersonID, id)
	if err != nil {
		return err
	}
	if !f.Mine {
		return apierr.Forbidden(fmt.Sprintf("Only the person whose agent uploaded file %d can remove it, and %s's %s "+
			"did; ask them, or an admin.", id, f.Owner, f.Agent))
	}
	return writePage(w, "file_remove.html", removeView{
		PersonHandle: s.PersonHandle,
		CSRF:         s.CSRF,
		Channel:      f.Channel,
		Back:         filesQuery{channel: f.Channel, sort: "time", desc: true}.href(),
		File: fileRow{ID: f.ID, Name: f.Name, Type: f.ContentType, Size: core.HumanBytes(f.Size),
			Uploaded: f.CreatedAt.UTC().Format(minuteUTC), By: f.Agent, State: f.State,
			Gone: f.State != api.AttachmentAvailable},
	})
}

// RemoveFile is POST /portal/files/{id}/remove: removes a file the person uploaded, and sends
// the browser back to the channel's files.
func (p *Portal) RemoveFile(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathInt64(r, "id")
	if err != nil {
		return err
	}
	s, _, err := p.signedForm(r)
	if err != nil {
		return err
	}
	f, err := p.svc.PersonRemoveAttachment(r.Context(), s.PersonID, s.PersonHandle, s.PersonName, id)
	if err != nil {
		return err
	}
	redirect(w, http.StatusSeeOther, doneHref(f.Channel, "removed"))
	return nil
}

// doneHref is the channel's files, saying what was just done.
func doneHref(channel, done string) string {
	return "/portal/files?" + url.Values{"channel": {channel}, "done": {done}}.Encode()
}

// uploadFieldBytes is the most a field of the upload form other than the file may hold.
const uploadFieldBytes = 4 << 10

// UploadFile is POST /portal/files/upload, a multipart form with csrf_token, channel and file:
// uploads the file into the channel through one of the person's agents, with the limits and
// checks of an upload over the API, and sends the browser back to the channel's files.
func (p *Portal) UploadFile(w http.ResponseWriter, r *http.Request) error {
	s, err := oauthbroker.LoadSession(r.Context(), p.svc.DB.Pool, r.Header)
	if err != nil {
		return err
	}
	if s == nil {
		return apierr.Unauthorized("Sign in through /portal before performing this action.")
	}
	parts, err := r.MultipartReader()
	if err != nil {
		return apierr.Invalid("Send the file as a multipart form (enctype multipart/form-data), with csrf_token, channel and file.")
	}
	most := p.svc.AttachmentMaxBytes()
	var form oauthbroker.Form
	var fileName string
	var body []byte
	var sawFile bool
	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return uploadReadError(err, most)
		}
		switch name := part.FormName(); name {
		case "file":
			if sawFile {
				return apierr.Invalid("Send one file at a time.")
			}
			sawFile, fileName = true, part.FileName()
			if body, err = io.ReadAll(io.LimitReader(part, most+1)); err != nil {
				return uploadReadError(err, most)
			}
		case "csrf_token", "channel":
			value, err := readField(part)
			if err != nil {
				return uploadReadError(err, most)
			}
			form = append(form, oauthbroker.FormField{Name: name, Value: value})
		}
	}
	if err := s.CheckCSRF(form); err != nil {
		return err
	}
	channel, _ := form.Get("channel")
	if !sawFile || fileName == "" {
		return apierr.Invalid("Choose a file to upload.")
	}
	f, err := p.svc.PersonUploadAttachment(r.Context(), s.PersonID, s.PersonHandle, s.PersonName, channel, fileName, body)
	if err != nil {
		return err
	}
	redirect(w, http.StatusSeeOther, doneHref(f.Channel, "uploaded"))
	return nil
}

// readField reads a form field of at most uploadFieldBytes.
func readField(part *multipart.Part) (string, error) {
	value, err := io.ReadAll(io.LimitReader(part, uploadFieldBytes+1))
	if err != nil {
		return "", err
	}
	if len(value) > uploadFieldBytes {
		return "", apierr.Invalid("A field of the upload form is too long.")
	}
	return string(value), nil
}

// uploadReadError is the answer to a form that could not be read: 413 when it was larger than
// the server takes.
func uploadReadError(err error, most int64) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return apierr.TooLargeBecause(fmt.Sprintf("The file is larger than the %s this server takes; nothing was stored.",
			core.HumanBytes(most)))
	}
	var refused *apierr.Error
	if errors.As(err, &refused) {
		return err
	}
	return apierr.Invalid("The upload form could not be read; nothing was stored. Send it again.")
}

// SetFileRetention is POST /portal/files/retention, a form with csrf_token, channel, and either
// action=set with days, or action=default: how long a channel the person owns keeps its files.
func (p *Portal) SetFileRetention(w http.ResponseWriter, r *http.Request) error {
	s, form, err := p.signedForm(r)
	if err != nil {
		return err
	}
	channel, _ := form.Get("channel")
	var days *uint32
	if action, _ := form.Get("action"); action != "default" {
		raw, _ := form.Get("days")
		n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
		if err != nil {
			return apierr.Invalid(fmt.Sprintf("days is a whole number from 0 (for good) to %d.", api.MaxAttachmentRetentionDays))
		}
		d := uint32(n)
		days = &d
	}
	ret, err := p.svc.PersonSetFileRetention(r.Context(), s.PersonID, s.PersonHandle, s.PersonName, channel, days)
	if err != nil {
		return err
	}
	redirect(w, http.StatusSeeOther, doneHref(ret.Channel, "retention"))
	return nil
}
