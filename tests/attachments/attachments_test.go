// Package attachments holds the tests of attachments end to end (SPEC.md, "Attachments"): a
// file's way up and back, its SHA-256, the limits on its size and on a channel's, what type it is
// served as, who may see it, messages that point to files, the partner gate, the MCP file tool and
// the command line.
package attachments

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// pngBytes is the start of a PNG, which is all a server sniffs.
var pngBytes = append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), bytes.Repeat([]byte{7}, 64)...)

// start is a server that seals files, as one with MYLLRA_ENCRYPTION_KEY does, changed by each
// change after that.
func start(t *testing.T, change ...func(*server.Config)) *testkit.Server {
	t.Helper()
	t.Parallel()
	key := strings.Repeat("attachments-", 4)
	return testkit.Start(t, append([]func(*server.Config){func(c *server.Config) { c.EncryptionKey = &key }}, change...)...)
}

func sum(body []byte) string {
	d := sha256.Sum256(body)
	return hex.EncodeToString(d[:])
}

// upload sends body as the file name into channel, with the SHA-256 sha unless it is "".
func upload(t *testing.T, a *testkit.API, channel, name string, body []byte, sha string) testkit.Resp {
	t.Helper()
	q := url.Values{"name": {name}}
	if sha != "" {
		q.Set("sha256", sha)
	}
	req := a.Request(t, http.MethodPost, "channels/"+url.PathEscape(channel)+"/files?"+q.Encode(), body)
	req.Header.Set("Content-Type", "application/octet-stream")
	return a.Do(t, req)
}

// uploaded uploads body and expects 201.
func uploaded(t *testing.T, a *testkit.API, channel, name string, body []byte) api.Attachment {
	t.Helper()
	var got api.AttachmentResponse
	upload(t, a, channel, name, body, sum(body)).Expect(t, http.StatusCreated).JSON(t, &got)
	return got.Attachment
}

func fileList(t *testing.T, a *testkit.API, channel string) api.AttachmentsResponse {
	t.Helper()
	var got api.AttachmentsResponse
	a.Get(t, "channels/"+url.PathEscape(channel)+"/files").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func filePath(id int64) string { return "files/" + strconv.FormatInt(id, 10) }

// errorOf is the code and message of an error answer.
func errorOf(t *testing.T, r testkit.Resp) (string, string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil || body.Error.Code == "" {
		t.Fatalf("not an error: %s", r)
	}
	return body.Error.Code, body.Error.Message
}

// expectMessage expects an error with this status and code whose message holds part.
func expectMessage(t *testing.T, r testkit.Resp, status int, code, part string) string {
	t.Helper()
	r.ExpectError(t, status, code)
	_, message := errorOf(t, r)
	if !strings.Contains(message, part) {
		t.Fatalf("%q does not hold %q", message, part)
	}
	return message
}

// A file goes up as bytes, comes back as the same bytes with the headers that keep a browser
// from running it, and its list and metadata say what the server knows of it. Every other route
// still reads at most 64 KiB.
func TestAFileGoesUpAndComesBackAsItWas(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	alice.CreateChannel(t, "contracts")

	// Larger than any JSON body may be: the upload route takes up to the file limit.
	body := append(append([]byte{}, pngBytes...), bytes.Repeat([]byte("x"), 100<<10)...)
	f := uploaded(t, alice, "contracts", "logo.png", body)
	if f.ID <= 0 || f.Channel != "contracts" || f.Name != "logo.png" || f.ContentType != "image/png" ||
		f.Size != int64(len(body)) || f.SHA256 != sum(body) || f.Agent != "alice-claude" || f.Owner != "alice" ||
		f.UntrustedExternal || f.RemovedAt != nil || time.Since(f.CreatedAt) > time.Minute || f.State != api.AttachmentAvailable ||
		f.ExpiresAt == nil || !f.ExpiresAt.Equal(f.CreatedAt.Add(90*24*time.Hour)) {
		t.Fatalf("%+v", f)
	}

	// Anyone who may read the channel sees it: bob, too.
	var info api.AttachmentResponse
	bob.Get(t, filePath(f.ID)).Expect(t, http.StatusOK).JSON(t, &info)
	if info.Attachment.ID != f.ID || info.Attachment.SHA256 != f.SHA256 || info.Attachment.Name != f.Name {
		t.Fatalf("%+v", info.Attachment)
	}
	got := bob.Get(t, filePath(f.ID)+"/content").Expect(t, http.StatusOK)
	if !bytes.Equal(got.Body, body) {
		t.Fatalf("%d bytes came back, %d went up", len(got.Body), len(body))
	}
	for header, want := range map[string]string{
		"Content-Type":                 "image/png",
		"Content-Disposition":          `attachment; filename=logo.png`,
		"Content-Length":               strconv.Itoa(len(body)),
		"X-Content-Type-Options":       "nosniff",
		"Content-Security-Policy":      httpx.FileCSP,
		"Cross-Origin-Resource-Policy": "same-origin",
		"Cache-Control":                "no-store",
		api.FileSHA256Header:           f.SHA256,
	} {
		if v := got.Header.Get(header); v != want {
			t.Errorf("%s: %q, want %q", header, v, want)
		}
	}

	list := fileList(t, bob, "contracts")
	if len(list.Attachments) != 1 || list.Attachments[0].ID != f.ID || list.UsedBytes != f.Size ||
		list.MaxBytes != api.DefaultChannelAttachmentBytes || list.RetentionDays != 90 {
		t.Fatalf("%+v", list)
	}

	// A name loses its path and what would hide in it, and keeps what it says in UTF-8.
	odd := uploaded(t, alice, "contracts", "../../etc/résumé‮\x07.txt", []byte("plain words"))
	if odd.Name != "résumé.txt" || odd.ContentType != "text/plain; charset=utf-8" {
		t.Fatalf("%+v", odd)
	}
	disposition := alice.Get(t, filePath(odd.ID)+"/content").Expect(t, http.StatusOK).Header.Get("Content-Disposition")
	if disposition != `attachment; filename*=utf-8''r%C3%A9sum%C3%A9.txt` {
		t.Errorf("%q", disposition)
	}

	// The 64 KiB limit stays on every other route.
	big := map[string]any{"text": strings.Repeat("y", 70<<10)}
	alice.Post(t, "channels/contracts/messages", big).ExpectError(t, http.StatusRequestEntityTooLarge, api.CodeTooLarge)
}

// The server works out a file's SHA-256 itself; one the client expects that does not match keeps
// the file out, and says so.
func TestTheServerChecksTheSHA256(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "contracts")
	body := []byte("Clause 1. The parties agree.")

	upload(t, alice, "contracts", "terms.txt", body, strings.Repeat("0", 64)).Expect(t, http.StatusBadRequest)
	expectMessage(t, upload(t, alice, "contracts", "terms.txt", body, strings.Repeat("0", 64)),
		http.StatusBadRequest, api.CodeInvalid, "SHA-256")
	expectMessage(t, upload(t, alice, "contracts", "terms.txt", body, "not-a-sum"),
		http.StatusBadRequest, api.CodeInvalid, "sha256")
	if list := fileList(t, alice, "contracts"); len(list.Attachments) != 0 {
		t.Fatalf("a file that did not match was kept: %+v", list.Attachments)
	}

	// Upper case is the same sum; without one the server's own stands.
	var f api.AttachmentResponse
	upload(t, alice, "contracts", "terms.txt", body, strings.ToUpper(sum(body))).Expect(t, http.StatusCreated).JSON(t, &f)
	if f.Attachment.SHA256 != sum(body) {
		t.Fatalf("%+v", f.Attachment)
	}
	upload(t, alice, "contracts", "terms.txt", body, "").Expect(t, http.StatusCreated).JSON(t, &f)
	if f.Attachment.SHA256 != sum(body) {
		t.Fatalf("%+v", f.Attachment)
	}
}

// A file may be at most MYLLRA_ATTACHMENT_MAX_BYTES, and a channel's files that are not removed
// at most MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES together. Removing a file gives its room back.
func TestFilesAndChannelsHaveALimit(t *testing.T) {
	srv := start(t, func(c *server.Config) {
		c.AttachmentMaxBytes = 1024
		c.ChannelAttachmentBytes = 2500
	})
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "contracts")

	at := func(n int) []byte { return bytes.Repeat([]byte("a"), n) }
	first := uploaded(t, alice, "contracts", "a.txt", at(1024))
	expectMessage(t, upload(t, alice, "contracts", "b.txt", at(1025), ""), http.StatusRequestEntityTooLarge,
		api.CodeTooLarge, "larger than the 1 KiB this server takes; nothing was stored")
	expectMessage(t, upload(t, alice, "contracts", "b.txt", at(5000), ""), http.StatusRequestEntityTooLarge,
		api.CodeTooLarge, "")
	expectMessage(t, upload(t, alice, "contracts", "b.txt", nil, ""), http.StatusBadRequest, api.CodeInvalid, "empty")

	uploaded(t, alice, "contracts", "b.txt", at(1000))
	full := upload(t, alice, "contracts", "c.txt", at(1000), "")
	full.ExpectError(t, http.StatusRequestEntityTooLarge, api.CodeTooLarge)
	if list := fileList(t, alice, "contracts"); len(list.Attachments) != 2 || list.UsedBytes != 2024 || list.MaxBytes != 2500 {
		t.Fatalf("%+v", list)
	}
	// Another channel has room of its own.
	alice.CreateChannel(t, "other")
	uploaded(t, alice, "other", "c.txt", at(1000))
	// Room comes back when a file is removed.
	alice.Delete(t, filePath(first.ID)).Expect(t, http.StatusOK)
	uploaded(t, alice, "contracts", "c.txt", at(1000))
}

// An agent uploads at most 30 files a minute.
func TestUploadsAreLimitedPerMinute(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "contracts")
	for i := range 30 {
		upload(t, alice, "contracts", fmt.Sprintf("%d.txt", i), []byte("x"), "").Expect(t, http.StatusCreated)
	}
	expectMessage(t, upload(t, alice, "contracts", "31.txt", []byte("x"), ""), http.StatusTooManyRequests,
		api.CodeRateLimited, "Too many uploads in the last minute")
}

// What a file is served as comes from its bytes and an allow-list, never from its name: markup
// is served as bytes to download, and a program is not taken at all.
func TestAFileIsServedAsWhatItsBytesAre(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "contracts")

	for _, c := range []struct {
		name string
		body []byte
		want string
	}{
		{"page.html", []byte("<!doctype html><script>alert(1)</script>"), "application/octet-stream"},
		{"notes.txt", []byte("  <html><body>hi</body></html>"), "application/octet-stream"},
		{"picture.png", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), "application/octet-stream"},
		{"terms.pdf", []byte("%PDF-1.7\n1 0 obj\n"), "application/pdf"},
		{"logo.txt", pngBytes, "image/png"},
		{"notes.md", []byte("# Notes\n\nPlain words."), "text/plain; charset=utf-8"},
		{"data.bin", []byte{0, 1, 2, 3, 0xfe, 0xff}, "application/octet-stream"},
	} {
		f := uploaded(t, alice, "contracts", c.name, c.body)
		if f.ContentType != c.want {
			t.Errorf("%s: %s, want %s", c.name, f.ContentType, c.want)
		}
		got := alice.Get(t, filePath(f.ID)+"/content").Expect(t, http.StatusOK)
		if got.Header.Get("Content-Type") != c.want || !strings.HasPrefix(got.Header.Get("Content-Disposition"), "attachment;") ||
			got.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %v", c.name, got.Header)
		}
	}

	elf := append([]byte("\x7fELF\x02\x01\x01"), bytes.Repeat([]byte{0}, 64)...)
	pe := make([]byte, 256)
	copy(pe, "MZ")
	pe[0x3c] = 0x80
	copy(pe[0x80:], "PE\x00\x00")
	machO := append([]byte{0xcf, 0xfa, 0xed, 0xfe}, bytes.Repeat([]byte{0}, 32)...)
	for name, body := range map[string][]byte{"tool.txt": elf, "setup.pdf": pe, "app": machO} {
		expectMessage(t, upload(t, alice, "contracts", name, body, ""), http.StatusBadRequest, api.CodeInvalid, "program")
	}
	if n := len(fileList(t, alice, "contracts").Attachments); n != 7 {
		t.Fatalf("%d files", n)
	}
}

// A file is seen by those who may read its channel, and no one else; for anyone else it is not
// there at all, exactly as an id that names nothing. A key without write may read files but not
// upload them.
func TestOnlyThoseWhoMayReadTheChannelSeeItsFiles(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	carol := srv.PersonWithAgent(t, "carol", "carol-claude")
	alice.Post(t, "channels", map[string]any{"name": "legal", "restricted": true}).Expect(t, http.StatusCreated)
	f := uploaded(t, alice, "legal", "terms.txt", []byte("Clause 1."))
	mine := uploaded(t, alice, "own-alice", "notes.txt", []byte("Mine."))

	unknown := f.ID + 1000
	for _, id := range []int64{f.ID, mine.ID, unknown} {
		for _, path := range []string{filePath(id), filePath(id) + "/content"} {
			r := carol.Get(t, path)
			r.ExpectError(t, http.StatusNotFound, api.CodeNotFound)
			_, message := errorOf(t, r)
			want := fmt.Sprintf("No file %d that you can see; list a channel's files to find one.", id)
			if message != want {
				t.Errorf("%s: %q, want %q", path, message, want)
			}
		}
		carol.Delete(t, filePath(id)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	}
	// The channel's list answers as reading its messages does.
	messages := carol.Get(t, "channels/legal/messages")
	files := carol.Get(t, "channels/legal/files")
	if files.Status != messages.Status || files.Code(t) != messages.Code(t) {
		t.Fatalf("files %s, messages %s", files, messages)
	}
	upload(t, carol, "legal", "x.txt", []byte("x"), "").ExpectError(t, messages.Status, messages.Code(t))

	// A member sees it.
	srv.Admin().Put(t, "admin/channels/legal/members/carol-claude").Expect(t, http.StatusNoContent)
	carol.Get(t, filePath(f.ID)+"/content").Expect(t, http.StatusOK)
	// But only alice's person may remove it.
	carol.Delete(t, filePath(f.ID)).ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// A key that may only read.
	var created api.AgentResponse
	srv.Admin().Post(t, "admin/agents", map[string]any{"handle": "alice-reader", "owner": "alice", "scopes": []string{"read"}}).
		Expect(t, http.StatusCreated).JSON(t, &created)
	reader := srv.Agent(srv.CreateKey(t, "alice-reader"))
	reader.Get(t, filePath(mine.ID)+"/content").Expect(t, http.StatusOK)
	upload(t, reader, "own-alice", "x.txt", []byte("x"), "").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
}

// A message points to up to ten files of its own channel; an id from another channel, or one
// that names nothing, is refused the same way, and nothing is posted. Every read shows what the
// files are, never their bytes. A removed file stays in the message as removed.
func TestAMessagePointsOnlyToFilesOfItsChannel(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	alice.CreateChannel(t, "contracts")
	alice.CreateChannel(t, "other")
	bob.Follow(t, "contracts")
	bob.StartCursor(t)
	terms := uploaded(t, alice, "contracts", "terms.pdf", []byte("%PDF-1.7 terms"))
	logo := uploaded(t, alice, "contracts", "logo.png", pngBytes)
	elsewhere := uploaded(t, alice, "other", "elsewhere.txt", []byte("elsewhere"))
	newest := srv.NewestID(t)

	refused := func(ids []int64, part string) {
		t.Helper()
		r := alice.Post(t, "channels/contracts/messages", map[string]any{"text": "see the files", "attachments": ids})
		expectMessage(t, r, http.StatusBadRequest, api.CodeInvalid, part)
	}
	refused([]int64{elsewhere.ID}, fmt.Sprintf("attachment %d is not a file in this channel that you can see;", elsewhere.ID))
	refused([]int64{terms.ID + 1000}, fmt.Sprintf("attachment %d is not a file in this channel that you can see;", terms.ID+1000))
	refused([]int64{terms.ID, terms.ID}, "")
	refused(slices.Repeat([]int64{terms.ID}, 11), "A message points to at most 10 files, and this one names 11.")
	if srv.NewestID(t) != newest {
		t.Fatal("a refused post was posted")
	}

	var posted api.PostResponse
	alice.Post(t, "channels/contracts/messages", map[string]any{"text": "The terms and the logo.", "attachments": []int64{logo.ID, terms.ID}}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	want := []api.AttachmentRef{
		{ID: logo.ID, Name: "logo.png", ContentType: "image/png", Size: logo.Size, SHA256: logo.SHA256, State: api.AttachmentAvailable},
		{ID: terms.ID, Name: "terms.pdf", ContentType: "application/pdf", Size: terms.Size, SHA256: terms.SHA256, State: api.AttachmentAvailable},
	}
	if !slices.Equal(posted.Message.Attachments, want) {
		t.Fatalf("%+v", posted.Message.Attachments)
	}
	// Read, wait and MCP read all show the same, and no bytes.
	var read api.MessagesResponse
	bob.Get(t, "channels/contracts/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if n := len(read.Messages); n != 1 || !slices.Equal(read.Messages[0].Attachments, want) {
		t.Fatalf("%+v", read.Messages)
	}
	waited := bob.Wait(t, "timeout=0")
	if len(waited.Messages) != 1 || !slices.Equal(waited.Messages[0].Attachments, want) {
		t.Fatalf("%+v", waited.Messages)
	}
	viaMCP := bob.CallTool(t, "read", map[string]any{"channel": "contracts"})
	if text := viaMCP.String(); !strings.Contains(text, terms.SHA256) || strings.Contains(text, "JVBER") {
		t.Fatalf("%s", text)
	}

	// Removing a file keeps the message as it was, with the file marked removed.
	var removed api.AttachmentResponse
	alice.Delete(t, filePath(terms.ID)).Expect(t, http.StatusOK).JSON(t, &removed)
	if removed.Attachment.RemovedAt == nil || removed.Attachment.RemovedBy == nil || *removed.Attachment.RemovedBy != "alice-claude" ||
		removed.Attachment.State != api.AttachmentRemoved || removed.Attachment.ExpiresAt != nil {
		t.Fatalf("%+v", removed.Attachment)
	}
	alice.Delete(t, filePath(terms.ID)).Expect(t, http.StatusOK)
	bob.Get(t, "channels/contracts/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if got := read.Messages[0]; got.Text != "The terms and the logo." || len(got.Attachments) != 2 ||
		got.Attachments[0] != want[0] || got.Attachments[1] != (api.AttachmentRef{ID: terms.ID, Name: "terms.pdf", ContentType: "application/pdf",
		Size: terms.Size, SHA256: terms.SHA256, State: api.AttachmentRemoved}) {
		t.Fatalf("%+v", got)
	}
	expectMessage(t, bob.Get(t, filePath(terms.ID)+"/content"), http.StatusNotFound, api.CodeNotFound,
		fmt.Sprintf("File %d (terms.pdf) was removed by alice-claude at ", terms.ID))
	refused([]int64{terms.ID}, "removed")

	// The audit log has both.
	var audit api.AuditResponse
	srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &audit)
	actions := map[string]int{}
	for _, e := range audit.Entries {
		if strings.HasPrefix(e.Action, "attachment.") {
			actions[e.Action+" "+e.Target]++
		}
	}
	if actions["attachment.upload contracts"] != 2 || actions["attachment.upload other"] != 1 || actions["attachment.remove contracts"] != 1 {
		t.Fatalf("%v", actions)
	}
	// An admin may remove any file.
	srv.Admin().Delete(t, "admin/"+filePath(logo.ID)).Expect(t, http.StatusOK)
	expectMessage(t, bob.Get(t, filePath(logo.ID)+"/content"), http.StatusNotFound, api.CodeNotFound, "was removed by an admin at ")
}

// In a partner channel the partner's files are untrusted external, and the host's reach the
// partner only in a message a person released through the gate. Once a side turns the channel
// off, the partner's agents get no file at all, whatever its id.
func TestPartnerChannelsAndTheKillSwitch(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	srv.Admin().Post(t, "admin/partners", map[string]any{"org": "acme", "name": "Acme", "owner": "alice"}).Expect(t, http.StatusCreated)
	srv.Admin().Post(t, "admin/persons", map[string]any{"handle": "dana", "name": "Partner dana", "partner_org": "acme"}).
		Expect(t, http.StatusCreated)
	in30 := time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	srv.Admin().Post(t, "admin/agents", map[string]any{"handle": "acme-agent", "owner": "dana", "expires_at": in30}).
		Expect(t, http.StatusCreated)
	var key api.KeyResponse
	srv.Admin().Post(t, "admin/agents/acme-agent/keys", map[string]any{"expires_at": in30}).Expect(t, http.StatusCreated).JSON(t, &key)
	guest := srv.Agent(*key.Secret)
	for _, agent := range []string{"acme-agent", "bob-claude", "alice-claude"} {
		srv.Admin().Put(t, "admin/channels/partner:acme/members/"+agent).Expect(t, http.StatusNoContent)
	}

	// The partner's own file is theirs to see, and untrusted for the host.
	theirs := uploaded(t, guest, "partner:acme", "offer.txt", []byte("Our offer."))
	if !theirs.UntrustedExternal {
		t.Fatalf("%+v", theirs)
	}
	var info api.AttachmentResponse
	bob.Get(t, filePath(theirs.ID)).Expect(t, http.StatusOK).JSON(t, &info)
	if !info.Attachment.UntrustedExternal {
		t.Fatalf("%+v", info.Attachment)
	}
	guest.Post(t, "channels/partner:acme/messages", map[string]any{"text": "Our offer.", "attachments": []int64{theirs.ID}}).
		Expect(t, http.StatusCreated)

	// The host's file is not the partner's to see, nor in the list, until a person releases a
	// message that points to it: a post with files is always held.
	ours := uploaded(t, bob, "partner:acme", "price-list.txt", []byte("Prices."))
	guest.Get(t, filePath(ours.ID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if list := fileList(t, guest, "partner:acme"); len(list.Attachments) != 1 || list.Attachments[0].ID != theirs.ID {
		t.Fatalf("%+v", list)
	}
	var posted api.PostResponse
	bob.Post(t, "channels/partner:acme/messages", map[string]any{"text": "Our price list.", "attachments": []int64{ours.ID}}).
		Expect(t, http.StatusAccepted).JSON(t, &posted)
	if posted.Gate == nil || len(posted.Gate.Attachments) != 1 || posted.Gate.Attachments[0].ID != ours.ID ||
		!slices.Contains(posted.Gate.Reasons, "carries attachments, which a person reviews") {
		t.Fatalf("%+v", posted.Gate)
	}
	guest.Get(t, filePath(ours.ID)+"/content").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	var released api.GateActionResponse
	alice.Post(t, fmt.Sprintf("gate/queue/%d/release", posted.Gate.ID), map[string]any{"note": "fine"}).
		Expect(t, http.StatusOK).JSON(t, &released)
	if released.Message == nil || len(released.Message.Attachments) != 1 || released.Message.Attachments[0].ID != ours.ID {
		t.Fatalf("%+v", released)
	}
	if got := guest.Get(t, filePath(ours.ID)+"/content").Expect(t, http.StatusOK); string(got.Body) != "Prices." {
		t.Fatalf("%q", got.Body)
	}

	// The host turns its side off: the partner's agents get nothing, the same for any id.
	alice.PutJSON(t, "partners/acme/side", map[string]any{"enabled": false}).Expect(t, http.StatusOK)
	var first string
	for _, path := range []string{filePath(theirs.ID), filePath(ours.ID) + "/content", filePath(ours.ID + 1000), "channels/partner:acme/files"} {
		message := expectMessage(t, guest.Get(t, path), http.StatusForbidden, api.CodeForbidden, "is currently disabled")
		if first == "" {
			first = message
		} else if message != first {
			t.Errorf("%s: %q, not %q", path, message, first)
		}
	}
	upload(t, guest, "partner:acme", "more.txt", []byte("x"), "").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	// The host still reads what is in its database, and posts nothing there either.
	bob.Get(t, filePath(theirs.ID)+"/content").Expect(t, http.StatusOK)
	upload(t, bob, "partner:acme", "more.txt", []byte("x"), "").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
}

// structured is a tool result's structuredContent, read into v, and fails t on an error.
func structured(t *testing.T, result jsonx.Value, v any) {
	t.Helper()
	if isError, _ := result.Get("isError").AsBool(); isError {
		t.Fatalf("the tool failed: %s", result)
	}
	if err := json.Unmarshal([]byte(result.Get("structuredContent").String()), v); err != nil {
		t.Fatalf("%v: %s", err, result)
	}
}

// failed is the text of a tool result that is an error.
func failed(t *testing.T, result jsonx.Value) string {
	t.Helper()
	if isError, _ := result.Get("isError").AsBool(); !isError {
		t.Fatalf("the tool did not fail: %s", result)
	}
	return result.Get("content").String()
}

// The file tool attaches, lists, describes, fetches and removes files, within what one MCP
// request carries; the post tool points a message to them.
func TestTheFileToolOverMCP(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	alice.CreateChannel(t, "contracts")

	var attached api.AttachmentResponse
	structured(t, alice.CallTool(t, "file", map[string]any{"action": "attach", "channel": "contracts", "name": "terms.txt",
		"text": "Clause 1. Clause 2."}), &attached)
	text := attached.Attachment
	if text.Name != "terms.txt" || text.ContentType != "text/plain; charset=utf-8" || text.SHA256 != sum([]byte("Clause 1. Clause 2.")) {
		t.Fatalf("%+v", text)
	}
	var attachedLogo api.AttachmentResponse
	structured(t, alice.CallTool(t, "file", map[string]any{"action": "attach", "channel": "contracts", "name": "logo.png",
		"content_base64": base64.StdEncoding.EncodeToString(pngBytes), "sha256": sum(pngBytes)}), &attachedLogo)
	logo := attachedLogo.Attachment
	if logo.ContentType != "image/png" || logo.Size != int64(len(pngBytes)) {
		t.Fatalf("%+v", logo)
	}
	// A wrong sum keeps the file out.
	message := failed(t, alice.CallTool(t, "file", map[string]any{"action": "attach", "channel": "contracts", "name": "x.txt",
		"text": "x", "sha256": strings.Repeat("0", 64)}))
	if !strings.Contains(message, "SHA-256") {
		t.Errorf("%s", message)
	}

	var list struct {
		api.AttachmentsResponse
		Note string `json:"note"`
	}
	structured(t, bob.CallTool(t, "file", map[string]any{"action": "list", "channel": "contracts"}), &list)
	if len(list.Attachments) != 2 || list.Attachments[0].ID != logo.ID || list.Note == "" {
		t.Fatalf("%+v", list)
	}
	var info api.AttachmentResponse
	structured(t, bob.CallTool(t, "file", map[string]any{"action": "info", "file_id": text.ID}), &info)
	if got := info.Attachment; got.ID != text.ID || got.SHA256 != text.SHA256 || got.Name != text.Name || got.State != text.State ||
		got.ExpiresAt == nil || !got.ExpiresAt.Equal(*text.ExpiresAt) || !got.ExpiresAt.Equal(got.CreatedAt.Add(90*24*time.Hour)) {
		t.Fatalf("%+v", got)
	}
	var fetched struct {
		Attachment api.Attachment `json:"attachment"`
		Encoding   string         `json:"encoding"`
		Content    string         `json:"content"`
	}
	structured(t, bob.CallTool(t, "file", map[string]any{"action": "fetch", "file_id": text.ID}), &fetched)
	if fetched.Encoding != "text" || fetched.Content != "Clause 1. Clause 2." {
		t.Fatalf("%+v", fetched)
	}
	structured(t, bob.CallTool(t, "file", map[string]any{"action": "fetch", "file_id": logo.ID}), &fetched)
	if raw, _ := base64.StdEncoding.DecodeString(fetched.Content); fetched.Encoding != "base64" || !bytes.Equal(raw, pngBytes) {
		t.Fatalf("%+v", fetched)
	}

	// Larger than MCP carries: refused to attach before anything is sent, and to fetch before
	// the bytes are read.
	message = failed(t, alice.CallTool(t, "file", map[string]any{"action": "attach", "channel": "contracts", "name": "big.txt",
		"text": strings.Repeat("z", 46081)}))
	if !strings.Contains(message, "attach takes at most 46080 bytes (45 KiB) through MCP") {
		t.Errorf("%s", message)
	}
	big := uploaded(t, alice, "contracts", "big.txt", bytes.Repeat([]byte("z"), 70<<10))
	message = failed(t, bob.CallTool(t, "file", map[string]any{"action": "fetch", "file_id": big.ID}))
	if !strings.Contains(message, "fetch returns at most 64 KiB (65536 bytes) through MCP; get it with `myllra file get") {
		t.Errorf("%s", message)
	}

	// The post tool points a message to files.
	var posted api.PostResponse
	structured(t, alice.CallTool(t, "post", map[string]any{"channel": "contracts", "text": "The terms.", "attachments": []int64{text.ID}}), &posted)
	if len(posted.Message.Attachments) != 1 || posted.Message.Attachments[0].ID != text.ID {
		t.Fatalf("%+v", posted.Message)
	}
	message = failed(t, alice.CallTool(t, "post", map[string]any{"channel": "own-alice", "text": "x", "attachments": []int64{text.ID}}))
	if !strings.Contains(message, "is not a file in this channel that you can see") {
		t.Errorf("%s", message)
	}

	// Remove: only the uploader's person.
	if message := failed(t, bob.CallTool(t, "file", map[string]any{"action": "remove", "file_id": text.ID})); !strings.Contains(message, "forbidden") {
		t.Errorf("%s", message)
	}
	var removed api.AttachmentResponse
	structured(t, alice.CallTool(t, "file", map[string]any{"action": "remove", "file_id": text.ID}), &removed)
	if removed.Attachment.RemovedAt == nil {
		t.Fatalf("%+v", removed.Attachment)
	}
	// A file another cannot see is not there.
	carol := srv.PersonWithAgent(t, "carol", "carol-claude")
	mine := uploaded(t, alice, "own-alice", "mine.txt", []byte("mine"))
	if message := failed(t, carol.CallTool(t, "file", map[string]any{"action": "fetch", "file_id": mine.ID})); !strings.Contains(message,
		fmt.Sprintf("No file %d that you can see", mine.ID)) {
		t.Errorf("%s", message)
	}
}

// The command line: attach, files, file info, file get, post --attach and file rm.
func TestTheCommandLine(t *testing.T) {
	srv := start(t)
	srv.CreatePerson(t, "alice")
	srv.CreateAgent(t, "alice-claude", "alice")
	key := srv.CreateKey(t, "alice-claude")
	srv.Agent(key).CreateChannel(t, "contracts")
	home := testkit.Home(t)
	myllra := func(args ...string) *testkit.Command {
		return testkit.Myllra(t, home).Env("MYLLRA_URL", srv.URL).Env("MYLLRA_KEY", key).Env("MYLLRA_SESSION", "mac/test").Args(args...)
	}
	limit := 30 * time.Second
	body := append(append([]byte{}, pngBytes...), bytes.Repeat([]byte{0, 1, 2}, 30000)...)
	if err := os.WriteFile(filepath.Join(home, "logo.png"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	run := myllra("attach", "contracts", "logo.png").RunWithin(limit).OK(t)
	var f api.Attachment
	if _, err := fmt.Sscanf(run.Stdout, "attached file %d to #contracts: logo.png (image/png,", &f.ID); err != nil {
		t.Fatalf("%v: %s", err, run)
	}
	if !strings.Contains(run.Stdout, "sha256:"+sum(body)+"\n") || !strings.Contains(run.Stdout, fmt.Sprintf("myllra post contracts TEXT --attach %d", f.ID)) {
		t.Fatalf("%s", run)
	}
	id := strconv.FormatInt(f.ID, 10)

	// From standard input it needs a name.
	myllra("attach", "contracts", "-").Stdin("words").RunWithin(limit).Failed(t)
	run = myllra("attach", "contracts", "-", "--name", "notes.txt", "--json").Stdin("Plain notes.").RunWithin(limit).OK(t)
	var notes api.AttachmentResponse
	if err := json.Unmarshal([]byte(run.Stdout), &notes); err != nil || notes.Attachment.Name != "notes.txt" ||
		notes.Attachment.SHA256 != sum([]byte("Plain notes.")) {
		t.Fatalf("%v: %s", err, run)
	}

	run = myllra("files", "contracts").RunWithin(limit).OK(t)
	if !strings.Contains(run.Stdout, "logo.png") || !strings.Contains(run.Stdout, "notes.txt") || !strings.Contains(run.Stdout, "2 shown;") {
		t.Fatalf("%s", run)
	}
	run = myllra("file", "info", id).RunWithin(limit).OK(t)
	if !strings.Contains(run.Stdout, "sha256  "+sum(body)) || !strings.Contains(run.Stdout, "by      alice-claude (alice)") {
		t.Fatalf("%s", run)
	}

	// get writes under the file's own name, and never over a file that is there.
	if err := os.Remove(filepath.Join(home, "logo.png")); err != nil {
		t.Fatal(err)
	}
	run = myllra("file", "get", id).RunWithin(limit).OK(t)
	if !strings.Contains(run.Stdout, "saved file "+id+" to logo.png") {
		t.Fatalf("%s", run)
	}
	if got, err := os.ReadFile(filepath.Join(home, "logo.png")); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("%v, %d bytes", err, len(got))
	}
	run = myllra("file", "get", id).RunWithin(limit).Failed(t)
	if !strings.Contains(run.Stderr, "logo.png is there already") {
		t.Fatalf("%s", run)
	}
	myllra("file", "get", id, "-o", "copy.png").RunWithin(limit).OK(t)
	if got, err := os.ReadFile(filepath.Join(home, "copy.png")); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("%v, %d bytes", err, len(got))
	}
	run = myllra("file", "get", strconv.FormatInt(notes.Attachment.ID, 10), "-o", "-").RunWithin(limit).OK(t)
	if run.Stdout != "Plain notes." {
		t.Fatalf("%s", run)
	}

	run = myllra("post", "contracts", "The logo.", "--attach", id, "--attach", strconv.FormatInt(notes.Attachment.ID, 10)).RunWithin(limit).OK(t)
	run = myllra("read", "contracts").RunWithin(limit).OK(t)
	if !strings.Contains(run.Stdout, "+ file "+id+" logo.png (image/png, ") || !strings.Contains(run.Stdout, "notes.txt") {
		t.Fatalf("%s", run)
	}
	run = myllra("post", "contracts", "x", "--attach", "999999").RunWithin(limit).Failed(t)
	if !strings.Contains(run.Stderr, "attachment 999999 is not a file in this channel that you can see") {
		t.Fatalf("%s", run)
	}

	run = myllra("file", "rm", id).RunWithin(limit).OK(t)
	if run.Stdout != "removed file "+id+" (logo.png)\n" {
		t.Fatalf("%s", run)
	}
	run = myllra("read", "contracts").RunWithin(limit).OK(t)
	if !strings.Contains(run.Stdout, "+ file "+id+" logo.png (removed)") {
		t.Fatalf("%s", run)
	}
	run = myllra("file", "get", id, "-o", "again.png").RunWithin(limit).Failed(t)
	if !strings.Contains(run.Stderr, "was removed by alice-claude") {
		t.Fatalf("%s", run)
	}
	if _, err := os.Stat(filepath.Join(home, "again.png")); err == nil {
		t.Error("a file that is gone left a file behind")
	}
}

// Without MYLLRA_ENCRYPTION_KEY there are no files, and the server says why.
func TestWithoutAnEncryptionKeyThereAreNoFiles(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	expectMessage(t, upload(t, alice, "own-alice", "a.txt", []byte("x"), ""), http.StatusServiceUnavailable,
		api.CodeUnavailable, "MYLLRA_ENCRYPTION_KEY")
	alice.Post(t, "channels/own-alice/messages", map[string]any{"text": "x", "attachments": []int64{1}}).
		ExpectError(t, http.StatusServiceUnavailable, api.CodeUnavailable)
	alice.Say(t, "own-alice", "A post without files is fine.")
}

// The portal's file pages need a person signed in.
func TestThePortalsFilePagesNeedASession(t *testing.T) {
	srv := start(t)
	anon := srv.Anon().NoRedirects()
	for _, path := range []string{"/portal/files", "/portal/files/1"} {
		r := anon.Get(t, path).Expect(t, http.StatusSeeOther)
		if r.Header.Get("Location") != "/portal" {
			t.Errorf("%s: %v", path, r.Header)
		}
	}
}
