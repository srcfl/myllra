package attachments

// How long files stay, removing a channel with its files, and the portal's file pages
// (srcfl/myllra#31), end to end.

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/tokens"
)

// expireNow marks file id expired as the server's sweep does, without waiting for its time: the
// sweep itself is core's to test.
func expireNow(t *testing.T, srv *testkit.Server, id int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := srv.DB.Pool.Exec(ctx, `update attachments set removed_at = now(), removed_by = 'retention',
	        removed_reason = 'expired' where id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.DB.Pool.Exec(ctx, "delete from attachment_blobs where attachment_id = $1", id); err != nil {
		t.Fatal(err)
	}
}

// backdate makes file id ago days older, straight in the database, with the guard that lets
// only a removal change a file's row off for the one update.
func backdate(t *testing.T, srv *testkit.Server, id int64, ago int) {
	t.Helper()
	ctx := context.Background()
	err := pgx.BeginFunc(ctx, srv.DB.Pool, func(tx pgx.Tx) error {
		for _, step := range []struct {
			sql  string
			args []any
		}{
			{"alter table attachments disable trigger attachments_guard", nil},
			{"update attachments set created_at = created_at - make_interval(days => $2) where id = $1", []any{id, ago}},
			{"alter table attachments enable trigger attachments_guard", nil},
		} {
			if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func retentionOf(t *testing.T, r testkit.Resp) api.FileRetention {
	t.Helper()
	var got api.FileRetentionResponse
	r.Expect(t, http.StatusOK).JSON(t, &got)
	return got.Retention
}

// A channel's retention over REST: anyone who reads the channel sees it, the person who owns it
// sets it, and an admin any channel's. Each file says when it expires under it.
func TestAChannelsRetentionOverREST(t *testing.T) {
	srv := start(t, func(c *server.Config) { c.AttachmentRetentionDays = 30 })
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	alice.CreateChannel(t, "contracts")
	f := uploaded(t, alice, "contracts", "terms.txt", []byte("Clause 1."))
	if f.ExpiresAt == nil || !f.ExpiresAt.Equal(f.CreatedAt.Add(30*24*time.Hour)) {
		t.Fatalf("%+v", f)
	}

	if r := retentionOf(t, bob.Get(t, "channels/contracts/file-retention")); r.Days != nil || r.DefaultDays != 30 || r.EffectiveDays != 30 {
		t.Fatalf("%+v", r)
	}
	expectMessage(t, bob.PutJSON(t, "channels/contracts/file-retention", map[string]any{"days": 1}), http.StatusForbidden,
		api.CodeForbidden, "Only the person who owns #contracts can change how long it keeps files")
	alice.PutJSON(t, "channels/contracts/file-retention", map[string]any{"days": 36501}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	alice.PutJSON(t, "channels/contracts/file-retention", map[string]any{"days": "7"}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	if r := retentionOf(t, alice.PutJSON(t, "channels/contracts/file-retention", map[string]any{"days": 0})); r.Days == nil ||
		*r.Days != 0 || r.EffectiveDays != 0 {
		t.Fatalf("%+v", r)
	}
	var info api.AttachmentResponse
	bob.Get(t, filePath(f.ID)).Expect(t, http.StatusOK).JSON(t, &info)
	if info.Attachment.ExpiresAt != nil || fileList(t, bob, "contracts").RetentionDays != 0 {
		t.Fatalf("a channel that keeps files for good expires one: %+v", info.Attachment)
	}
	if r := retentionOf(t, alice.Delete(t, "channels/contracts/file-retention")); r.Days != nil || r.EffectiveDays != 30 {
		t.Fatalf("%+v", r)
	}

	// An admin sets any channel's.
	if r := retentionOf(t, srv.Admin().PutJSON(t, "admin/channels/own-bob/file-retention", map[string]any{"days": 7})); r.EffectiveDays != 7 {
		t.Fatalf("%+v", r)
	}
	if r := retentionOf(t, bob.Get(t, "channels/own/file-retention")); r.Channel != "own-bob" || r.EffectiveDays != 7 {
		t.Fatalf("%+v", r)
	}
	if r := retentionOf(t, srv.Admin().Delete(t, "admin/channels/own-bob/file-retention")); r.Days != nil {
		t.Fatalf("%+v", r)
	}
	srv.Admin().PutJSON(t, "admin/channels/nope/file-retention", map[string]any{"days": 7}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	alice.PutJSON(t, "channels/own-bob/file-retention", map[string]any{"days": 7}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	var audit api.AuditResponse
	srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &audit)
	changes := 0
	for _, e := range audit.Entries {
		if e.Action == "channel.file_retention" {
			changes++
		}
	}
	if changes != 4 {
		t.Errorf("%d retention changes audited", changes)
	}
}

// An expired file reads as expired everywhere: in a message, in its info, and in its content,
// which is gone; it frees its room and no new message points to it.
func TestAnExpiredFileReadsAsExpired(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	alice.CreateChannel(t, "contracts")
	f := uploaded(t, alice, "contracts", "terms.txt", []byte("Clause 1."))
	alice.Post(t, "channels/contracts/messages", map[string]any{"text": "The terms.", "attachments": []int64{f.ID}}).
		Expect(t, http.StatusCreated)
	expireNow(t, srv, f.ID)

	var read api.MessagesResponse
	bob.Get(t, "channels/contracts/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if refs := read.Messages[0].Attachments; len(refs) != 1 || refs[0].State != api.AttachmentExpired || refs[0].Name != "terms.txt" {
		t.Fatalf("%+v", refs)
	}
	var info api.AttachmentResponse
	bob.Get(t, filePath(f.ID)).Expect(t, http.StatusOK).JSON(t, &info)
	if info.Attachment.State != api.AttachmentExpired || info.Attachment.ExpiresAt != nil || *info.Attachment.RemovedBy != api.RetentionRemover {
		t.Fatalf("%+v", info.Attachment)
	}
	expectMessage(t, bob.Get(t, filePath(f.ID)+"/content"), http.StatusNotFound, api.CodeNotFound,
		fmt.Sprintf("File %d (terms.txt) expired at ", f.ID))
	if list := fileList(t, bob, "contracts"); list.UsedBytes != 0 || list.Attachments[0].State != api.AttachmentExpired {
		t.Fatalf("%+v", list)
	}
	expectMessage(t, alice.Post(t, "channels/contracts/messages", map[string]any{"text": "again", "attachments": []int64{f.ID}}),
		http.StatusBadRequest, api.CodeInvalid, fmt.Sprintf("File %d expired, so a new message cannot point to it", f.ID))
	viaMCP := bob.CallTool(t, "read", map[string]any{"channel": "contracts"}).String()
	if !strings.Contains(viaMCP, `"state":"expired"`) && !strings.Contains(viaMCP, `\"state\":\"expired\"`) {
		t.Errorf("%s", viaMCP)
	}
}

// A file whose expires_at has passed is not handed out before the sweep comes, though its bytes
// are still stored: REST, MCP and the portal answer as they do once it was swept.
func TestAFilePastItsExpiryIsNotHandedOut(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "contracts")
	f := uploaded(t, alice, "contracts", "terms.txt", []byte("Clause 1."))
	alice.Get(t, filePath(f.ID)+"/content").Expect(t, http.StatusOK)
	backdate(t, srv, f.ID, 91)

	var info api.AttachmentResponse
	alice.Get(t, filePath(f.ID)).Expect(t, http.StatusOK).JSON(t, &info)
	if info.Attachment.State != api.AttachmentExpired || info.Attachment.ExpiresAt != nil {
		t.Fatalf("%+v", info.Attachment)
	}
	expired := fmt.Sprintf("File %d (terms.txt) expired at ", f.ID)
	expectMessage(t, alice.Get(t, filePath(f.ID)+"/content"), http.StatusNotFound, api.CodeNotFound, expired)
	if text := failed(t, alice.CallTool(t, "file", map[string]any{"action": "fetch", "file_id": f.ID})); !strings.Contains(text, expired) {
		t.Errorf("fetch: %s", text)
	}
	portal := signIn(t, srv, "alice").do(t, http.MethodGet, fmt.Sprintf("/portal/files/%d", f.ID), "", nil)
	if portal.Status != http.StatusNotFound || !strings.Contains(string(portal.Body), expired) {
		t.Errorf("the portal: %s", portal)
	}
	// No sweep ran: the bytes are still stored.
	var stored int
	if err := srv.DB.Pool.QueryRow(context.Background(), "select count(*) from attachment_blobs where attachment_id = $1", f.ID).
		Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("%d blobs, %v", stored, err)
	}
}

// A team channel that held files but never a message may be removed, and its files go with it.
func TestAChannelWithFilesCanBeRemoved(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "oops")
	f := uploaded(t, alice, "oops", "a.txt", []byte("words"))
	alice.Delete(t, "channels/oops").Expect(t, http.StatusNoContent)
	alice.Get(t, filePath(f.ID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	var n int
	if err := srv.DB.Pool.QueryRow(context.Background(), "select count(*) from attachments where id = $1", f.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows: %v", n, err)
	}
}

// The file tool shows and sets a channel's retention; the command line too.
func TestRetentionOverMCPAndTheCommandLine(t *testing.T) {
	srv := start(t)
	srv.CreatePerson(t, "alice")
	srv.CreateAgent(t, "alice-claude", "alice")
	key := srv.CreateKey(t, "alice-claude")
	alice := srv.Agent(key)
	alice.CreateChannel(t, "contracts")

	var got api.FileRetentionResponse
	structured(t, alice.CallTool(t, "file", map[string]any{"action": "retention", "channel": "contracts", "days": 14}), &got)
	if got.Retention.EffectiveDays != 14 || got.Retention.Days == nil {
		t.Fatalf("%+v", got)
	}
	structured(t, alice.CallTool(t, "file", map[string]any{"action": "retention", "channel": "contracts"}), &got)
	if got.Retention.EffectiveDays != 14 {
		t.Fatalf("%+v", got)
	}
	structured(t, alice.CallTool(t, "file", map[string]any{"action": "retention", "channel": "contracts", "use_default": true}), &got)
	if got.Retention.Days != nil || got.Retention.EffectiveDays != 90 {
		t.Fatalf("%+v", got)
	}

	home := testkit.Home(t)
	myllra := func(args ...string) *testkit.Command {
		return testkit.Myllra(t, home).Env("MYLLRA_URL", srv.URL).Env("MYLLRA_KEY", key).Env("MYLLRA_SESSION", "mac/test").Args(args...)
	}
	limit := 30 * time.Second
	if run := myllra("channel", "retention", "contracts").RunWithin(limit).OK(t); run.Stdout !=
		"#contracts keeps a file 90 days after its upload, as the server does\n" {
		t.Fatalf("%s", run)
	}
	if run := myllra("channel", "retention", "contracts", "0").RunWithin(limit).OK(t); run.Stdout !=
		"#contracts keeps files for good (its own retention; the server's is 90 days)\n" {
		t.Fatalf("%s", run)
	}
	if run := myllra("channel", "retention", "contracts", "--default").RunWithin(limit).OK(t); !strings.Contains(run.Stdout, "as the server does") {
		t.Fatalf("%s", run)
	}
	myllra("channel", "retention", "contracts", "7", "--default").RunWithin(limit).Failed(t)
	myllra("channel", "retention", "contracts", "36501").RunWithin(limit).Failed(t)
	uploaded(t, alice, "contracts", "a.txt", []byte("words"))
	if run := myllra("files", "contracts").RunWithin(limit).OK(t); !strings.Contains(run.Stdout, "EXPIRES") ||
		!strings.Contains(run.Stdout, "kept 90 days") {
		t.Fatalf("%s", run)
	}
}

// ---- the portal, as a person's browser ----

// browser is a person signed in to /portal; like a browser's form post, it follows no redirect.
type browser struct {
	srv          *testkit.Server
	cookie, csrf string
}

// signIn signs person in to /portal straight through the database.
func signIn(t *testing.T, srv *testkit.Server, person string) browser {
	t.Helper()
	token := fmt.Sprintf("test-session-%s-%d", person, rand.Uint64())
	csrf := fmt.Sprintf("csrf-%s-%d", person, rand.Uint64())
	hash := tokens.Hash(token)
	if _, err := srv.DB.Pool.Exec(context.Background(),
		`insert into web_sessions (token_hash, person_id, csrf_token, expires_at)
		 select $1, id, $2, now() + interval '1 hour' from persons where handle = $3`, hash[:], csrf, person); err != nil {
		t.Fatal(err)
	}
	return browser{srv: srv, cookie: "myllra_session=" + token, csrf: csrf}
}

func (b browser) do(t *testing.T, method, path, contentType string, body []byte) testkit.Resp {
	t.Helper()
	req, err := http.NewRequest(method, b.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", b.cookie)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return b.srv.Anon().NoRedirects().Do(t, req)
}

func (b browser) get(t *testing.T, path string) string {
	t.Helper()
	return string(b.do(t, http.MethodGet, path, "", nil).Expect(t, http.StatusOK).Body)
}

// form posts fields, names and values in turn, as a form.
func (b browser) form(t *testing.T, path string, fields ...string) testkit.Resp {
	t.Helper()
	v := url.Values{}
	for i := 0; i+1 < len(fields); i += 2 {
		v.Add(fields[i], fields[i+1])
	}
	return b.do(t, http.MethodPost, path, "application/x-www-form-urlencoded", []byte(v.Encode()))
}

// upload posts the portal's upload form.
func (b browser) upload(t *testing.T, csrf, channel, name string, body []byte) testkit.Resp {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for field, value := range map[string]string{"csrf_token": csrf, "channel": channel} {
		if err := w.WriteField(field, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := w.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.do(t, http.MethodPost, "/portal/files/upload", w.FormDataContentType(), buf.Bytes())
}

func seeOther(t *testing.T, r testkit.Resp, location string) {
	t.Helper()
	r.Expect(t, http.StatusSeeOther)
	if got := r.Header.Get("Location"); got != location {
		t.Fatalf("to %q, want %q", got, location)
	}
}

// A person uploads a file in the portal, which goes in through an agent of theirs with the API's
// limits and checks, and removes one they uploaded after a confirmation; another person's file
// has no Remove, and a form without the CSRF token changes nothing.
func TestThePortalUploadsAndRemovesFiles(t *testing.T) {
	srv := start(t, func(c *server.Config) { c.AttachmentMaxBytes, c.ChannelAttachmentBytes = 4096, 1<<20 })
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	alice.CreateChannel(t, "contracts")
	theirs := uploaded(t, bob, "contracts", "theirs.txt", []byte("Bob's."))
	b := signIn(t, srv, "alice")

	page := b.get(t, "/portal/files?channel=contracts")
	for _, want := range []string{`action="/portal/files/upload"`, `<option value="contracts" selected>#contracts</option>`,
		`How long #contracts keeps files`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(page, fmt.Sprintf("/portal/files/%d/remove", theirs.ID)) {
		t.Error("another person's file has a Remove")
	}

	// Uploads: without the CSRF token nothing is stored; with it, the file goes in.
	b.upload(t, "wrong", "contracts", "notes.txt", []byte("Plain notes.")).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	b.upload(t, b.csrf, "contracts", "big.txt", bytes.Repeat([]byte("x"), 4097)).ExpectError(t, http.StatusRequestEntityTooLarge, api.CodeTooLarge)
	b.upload(t, b.csrf, "contracts", "run", append([]byte("\x7fELF\x02\x01\x01"), make([]byte, 64)...)).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	b.upload(t, b.csrf, "own-bob", "notes.txt", []byte("x")).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if list := fileList(t, alice, "contracts"); len(list.Attachments) != 1 {
		t.Fatalf("a refused upload stored a file: %+v", list)
	}
	seeOther(t, b.upload(t, b.csrf, "contracts", "notes.txt", []byte("Plain notes.")), "/portal/files?channel=contracts&done=uploaded")
	list := fileList(t, bob, "contracts")
	f := list.Attachments[0]
	if f.Name != "notes.txt" || f.Agent != "alice-claude" || f.Session != "portal" || f.SHA256 != sum([]byte("Plain notes.")) {
		t.Fatalf("%+v", f)
	}
	if page := b.get(t, "/portal/files?channel=contracts&done=uploaded"); !strings.Contains(page, "The file was uploaded.") {
		t.Error("the page does not say the file went up")
	}

	// Removing asks first, and only the uploader's person may.
	remove := fmt.Sprintf("/portal/files/%d/remove", f.ID)
	if page := b.get(t, remove); !strings.Contains(page, `<form method="post" action="`+remove+`"`) || !strings.Contains(page, "notes.txt") {
		t.Fatalf("%s", page)
	}
	if info := fileList(t, bob, "contracts").Attachments[0]; info.State != api.AttachmentAvailable {
		t.Fatal("the confirmation removed the file")
	}
	b.do(t, http.MethodGet, fmt.Sprintf("/portal/files/%d/remove", theirs.ID), "", nil).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	b.form(t, fmt.Sprintf("/portal/files/%d/remove", theirs.ID), "csrf_token", b.csrf).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	b.form(t, remove).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	b.form(t, remove, "csrf_token", "wrong").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	seeOther(t, b.form(t, remove, "csrf_token", b.csrf), "/portal/files?channel=contracts&done=removed")
	var info api.AttachmentResponse
	bob.Get(t, filePath(f.ID)).Expect(t, http.StatusOK).JSON(t, &info)
	if info.Attachment.State != api.AttachmentRemoved || *info.Attachment.RemovedBy != "alice" {
		t.Fatalf("%+v", info.Attachment)
	}
	// Gone files are hidden unless asked for.
	if page := b.get(t, "/portal/files?channel=contracts"); strings.Contains(page, "notes.txt") || !strings.Contains(page, "1 removed or expired") {
		t.Errorf("%s", page)
	}
	if page := b.get(t, "/portal/files?channel=contracts&gone=1"); !strings.Contains(page, "notes.txt") {
		t.Errorf("%s", page)
	}

	// The owner sets the channel's retention in the portal; another person may not.
	seeOther(t, b.form(t, "/portal/files/retention", "csrf_token", b.csrf, "channel", "contracts", "action", "set", "days", "45"),
		"/portal/files?channel=contracts&done=retention")
	if r := retentionOf(t, bob.Get(t, "channels/contracts/file-retention")); r.EffectiveDays != 45 {
		t.Fatalf("%+v", r)
	}
	b.form(t, "/portal/files/retention", "csrf_token", b.csrf, "channel", "contracts", "days", "lots").
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	seeOther(t, b.form(t, "/portal/files/retention", "csrf_token", b.csrf, "channel", "contracts", "action", "default"),
		"/portal/files?channel=contracts&done=retention")
	bb := signIn(t, srv, "bob")
	bb.form(t, "/portal/files/retention", "csrf_token", bb.csrf, "channel", "contracts", "days", "1").
		ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	var audit api.AuditResponse
	srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &audit)
	byPerson := map[string]int{}
	for _, e := range audit.Entries {
		if e.ActorType == "person" {
			byPerson[e.Action]++
		}
	}
	if byPerson["attachment.upload"] != 1 || byPerson["attachment.remove"] != 1 || byPerson["channel.file_retention"] != 2 {
		t.Errorf("%v", byPerson)
	}
}

// The portal's list pages by the server, and says what the whole channel holds.
func TestThePortalListPages(t *testing.T) {
	srv := start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-claude")
	alice.CreateChannel(t, "contracts")
	ctx := context.Background()
	// More files than a page holds, written straight to the database: the upload limit is 30 a
	// minute. Rows without bytes do for a list.
	var owner, agent, channel int64
	if err := srv.DB.Pool.QueryRow(ctx, `select a.owner_id, a.id, c.id from agents a, channels c
	        where a.handle = 'alice-claude' and c.name = 'contracts'`).Scan(&owner, &agent, &channel); err != nil {
		t.Fatal(err)
	}
	for i := range 55 {
		if _, err := srv.DB.Pool.Exec(ctx, `insert into attachments (channel_id, agent_id, owner_id, session, name, content_type, size, sha256)
		        values ($1, $2, $3, 'default', $4, 'text/plain', 10, $5)`, channel, agent, owner, "f"+strconv.Itoa(i)+".txt",
			strings.Repeat("0", 64)); err != nil {
			t.Fatal(err)
		}
	}
	b := signIn(t, srv, "alice")
	first := b.get(t, "/portal/files?channel=contracts")
	if !strings.Contains(first, "Page 1 of 2") || !strings.Contains(first, "55 files, 550 B of the 500 MiB") ||
		!strings.Contains(first, "page=2") || strings.Contains(first, "Previous") {
		t.Fatalf("%s", first)
	}
	second := b.get(t, "/portal/files?channel=contracts&order=desc&page=2&sort=time")
	if !strings.Contains(second, "Page 2 of 2") || !strings.Contains(second, "f0.txt") || strings.Contains(second, "f54.txt") ||
		!strings.Contains(second, "55 files, 550 B") {
		t.Fatalf("%s", second)
	}
}
