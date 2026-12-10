package core_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/testkit"
)

// fileWorld is a msgWorld whose server seals files, as one with MYLLRA_ENCRYPTION_KEY does.
func fileWorld(t *testing.T, change ...func(*core.Deps)) *msgWorld {
	t.Helper()
	t.Parallel()
	cipher, err := crypto.NewSecretCipher(strings.Repeat("k", 32))
	if err != nil {
		t.Fatal(err)
	}
	d := testkit.NewDB(t)
	deps := core.Deps{DB: d, Cipher: cipher}
	for _, f := range change {
		f(&deps)
	}
	return &msgWorld{t: t, ctx: context.Background(), db: d, s: core.New(deps)}
}

func (w *msgWorld) upload(c *core.Caller, channel, name string, body []byte) api.Attachment {
	w.t.Helper()
	f, err := w.s.UploadAttachment(w.ctx, c, channel, api.UploadQuery{Name: name}, body)
	if err != nil {
		w.t.Fatalf("upload %s to %s: %v", name, channel, err)
	}
	return f
}

// The store keeps one blob per attachment, gives back what it was given, says ErrNoBlob for one
// it does not hold, takes a blob away and does not mind taking it away twice. A blob is written
// once: neither a second Put nor an update changes it.
func TestPostgresBlobsKeepOneBlobPerAttachment(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	f := w.upload(alice, "contracts", "a.txt", []byte("first"))
	store := core.PostgresBlobs{}

	// The upload put its own blob there; take it away, then put and read raw bytes back.
	if err := store.Delete(w.ctx, w.db.Pool, f.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(w.ctx, w.db.Pool, f.ID); !errors.Is(err, core.ErrNoBlob) {
		t.Fatalf("after delete: %v", err)
	}
	if err := store.Delete(w.ctx, w.db.Pool, f.ID); err != nil {
		t.Fatalf("delete twice: %v", err)
	}
	raw := []byte{0, 1, 2, 255, 'x'}
	if err := store.Put(w.ctx, w.db.Pool, f.ID, raw); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(w.ctx, w.db.Pool, f.ID); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("%v, %v", got, err)
	}
	if err := store.Put(w.ctx, w.db.Pool, f.ID, []byte("other")); err == nil {
		t.Error("a second put replaced the blob")
	}
	if _, err := w.db.Pool.Exec(w.ctx, "update attachment_blobs set data = 'x' where attachment_id = $1", f.ID); err == nil {
		t.Error("an update changed the blob")
	}
	if _, err := store.Get(w.ctx, w.db.Pool, f.ID+1000); !errors.Is(err, core.ErrNoBlob) {
		t.Fatalf("unknown id: %v", err)
	}
	// Put needs the attachment's row.
	if err := store.Put(w.ctx, w.db.Pool, f.ID+1000, raw); err == nil {
		t.Error("a blob went in without its attachment")
	}
}

// What the database holds of a file is sealed: neither its text nor its bytes are there, and it
// opens only as its own attachment.
func TestFilesAreSealedAtRest(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	body := []byte("clause 7: the term is two years and renews by itself")
	f := w.upload(alice, "contracts", "terms.txt", body)
	sum := sha256.Sum256(body)
	if f.SHA256 != hex.EncodeToString(sum[:]) || f.Size != int64(len(body)) || f.ContentType != "text/plain; charset=utf-8" ||
		f.Channel != "contracts" || f.Agent != "alice-claude" || f.Owner != "alice" || f.Name != "terms.txt" {
		t.Fatalf("%+v", f)
	}
	var stored []byte
	if err := w.db.Pool.QueryRow(w.ctx, "select data from attachment_blobs where attachment_id = $1", f.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("clause 7")) || bytes.Contains(stored, body[10:30]) {
		t.Fatal("the stored blob holds the plain text")
	}
	if len(stored) != len(body)+1+12+16 {
		t.Errorf("stored %d bytes for %d", len(stored), len(body))
	}
	got, back, err := w.s.AttachmentContent(w.ctx, alice, f.ID)
	if err != nil || !bytes.Equal(back, body) || got.ID != f.ID {
		t.Fatalf("%+v %q %v", got, back, err)
	}
	// Another attachment's sealed bytes do not open as this one's: the id is bound in.
	g := w.upload(alice, "contracts", "other.txt", []byte("other text"))
	w.exec(`alter table attachment_blobs disable trigger attachment_blobs_guard`)
	w.exec(`update attachment_blobs set data = (select data from attachment_blobs where attachment_id = $1) where attachment_id = $2`, f.ID, g.ID)
	w.exec(`alter table attachment_blobs enable trigger attachment_blobs_guard`)
	if _, _, err := w.s.AttachmentContent(w.ctx, alice, g.ID); err == nil {
		t.Fatal("a swapped blob opened")
	}
}

// An attachment never changes and is not deleted while its channel is there; it is removed or
// expires once, and a link points only within its channel, only to a file still there, and never
// changes either.
func TestAttachmentRowsAndLinksNeverChange(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	w.channel(alice, "elsewhere")
	f := w.upload(alice, "contracts", "a.txt", []byte("words"))
	m := w.post(alice, "contracts", api.PostRequest{Text: "see the file", Attachments: []int64{f.ID}}).Message
	other := w.say(alice, "elsewhere", "no files here")
	for _, sql := range []string{
		"update attachments set name = 'b.txt' where id = $1",
		"update attachments set size = 1 where id = $1",
		"update attachments set channel_id = (select id from channels where name = 'elsewhere') where id = $1",
		"delete from attachments where id = $1",
		"update message_attachments set position = 3 where attachment_id = $1",
		"delete from message_attachments where attachment_id = $1",
	} {
		if _, err := w.db.Pool.Exec(w.ctx, sql, f.ID); err == nil {
			t.Errorf("%s went through", sql)
		}
	}
	if _, err := w.db.Pool.Exec(w.ctx, "insert into message_attachments (message_id, attachment_id, position) values ($1, $2, 0)",
		other.ID, f.ID); err == nil {
		t.Error("a message in another channel points to the file")
	}
	for _, sql := range []string{
		// A removal says why, and the reason is one of two.
		"update attachments set removed_at = now(), removed_by = 'alice-claude' where id = $1",
		"update attachments set removed_at = now(), removed_by = 'alice-claude', removed_reason = 'lost' where id = $1",
		"update attachments set removed_reason = 'removed' where id = $1",
	} {
		if _, err := w.db.Pool.Exec(w.ctx, sql, f.ID); err == nil {
			t.Errorf("%s went through", sql)
		}
	}
	w.exec("update attachments set removed_at = now(), removed_by = 'alice-claude', removed_reason = 'removed' where id = $1", f.ID)
	for _, reason := range []string{"removed", "expired"} {
		if _, err := w.db.Pool.Exec(w.ctx, "update attachments set removed_at = now(), removed_by = 'x', removed_reason = $2 where id = $1",
			f.ID, reason); err == nil {
			t.Errorf("removed twice, the second time %s", reason)
		}
	}
	got, err := w.s.Get(w.ctx, alice, m.ID)
	if refs := got.Message.Attachments; err != nil || len(refs) != 1 || refs[0].State != api.AttachmentRemoved || refs[0].Name != "a.txt" {
		t.Fatalf("%+v %v", got.Message.Attachments, err)
	}
	// Nothing new points to a file whose bytes are gone, whatever the code above checked.
	again := w.say(alice, "contracts", "and again")
	_, err = w.db.Pool.Exec(w.ctx, "insert into message_attachments (message_id, attachment_id, position) values ($1, $2, 0)", again.ID, f.ID)
	if err == nil || !strings.Contains(err.Error(), "was removed or expired; nothing new may point to it") {
		t.Errorf("a new message points to the removed file: %v", err)
	}
}

// Files take room in their channel up to its limit; a removed file gives its room back.
func TestAChannelsFilesTakeAtMostItsRoom(t *testing.T) {
	w := fileWorld(t, func(d *core.Deps) { d.AttachmentMaxBytes, d.ChannelAttachmentBytes = 10, 25 })
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	ten := []byte("0123456789")
	_, err := w.s.UploadAttachment(w.ctx, alice, "contracts", api.UploadQuery{Name: "big"}, append(ten, '!'))
	wantError(t, err, http.StatusRequestEntityTooLarge, api.CodeTooLarge, "The file is larger than the 10 B this server takes; nothing was stored.")
	first := w.upload(alice, "contracts", "one", ten)
	w.upload(alice, "contracts", "two", ten)
	_, err = w.s.UploadAttachment(w.ctx, alice, "contracts", api.UploadQuery{Name: "three"}, ten)
	wantError(t, err, http.StatusRequestEntityTooLarge, api.CodeTooLarge, "")
	list, err := w.s.Attachments(w.ctx, alice, "contracts", api.AttachmentsQuery{})
	if err != nil || len(list.Attachments) != 2 || list.UsedBytes != 20 || list.MaxBytes != 25 || list.Attachments[0].Name != "two" {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := w.s.RemoveAttachment(w.ctx, alice, first.ID); err != nil {
		t.Fatal(err)
	}
	w.upload(alice, "contracts", "three", ten)
}

// A channel that ever held a file stays, as one that held a message does.
func TestAChannelThatHeldAFileIsNotRemoved(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "oops")
	f := w.upload(alice, "oops", "a.txt", []byte("words"))
	if _, err := w.s.RemoveAttachment(w.ctx, alice, f.ID); err != nil {
		t.Fatal(err)
	}
	_, err := w.s.RemoveChannel(w.ctx, alice, "oops")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "#oops holds files (the newest is "+strconv.FormatInt(f.ID, 10)+"), so it stays: a channel "+
		"that ever held a file is never removed, so that nothing in it is lost.")
	err = w.s.AdminRemoveChannel(w.ctx, core.NewAdmin(nil), "oops")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "")
}

// Without a key to seal them with, the server takes and gives out no file.
func TestWithoutAKeyThereAreNoFiles(t *testing.T) {
	t.Parallel()
	d := testkit.NewDB(t)
	w := &msgWorld{t: t, ctx: context.Background(), db: d, s: core.New(core.Deps{DB: d})}
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	_, err := w.s.UploadAttachment(w.ctx, alice, "contracts", api.UploadQuery{Name: "a.txt"}, []byte("x"))
	wantError(t, err, http.StatusServiceUnavailable, api.CodeUnavailable, core.AttachmentsOff)
	_, _, err = w.s.AttachmentContent(w.ctx, alice, 1)
	wantError(t, err, http.StatusServiceUnavailable, api.CodeUnavailable, core.AttachmentsOff)
	_, err = w.s.Post(w.ctx, alice, "contracts", api.PostRequest{Text: "x", Attachments: []int64{1}})
	wantError(t, err, http.StatusServiceUnavailable, api.CodeUnavailable, core.AttachmentsOff)
	// A post without files is no business of theirs.
	w.say(alice, "contracts", "still here")
}

// A person sees in the portal the files of the channels a live agent of theirs may read, and
// nothing else: another person's own channel, a channel they have no live agent for, and anything
// at all for a partner organisation's person look as if they were not there.
func TestAPersonSeesTheFilesTheirAgentsMayRead(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	bob := w.personWithAgent("bob", "bob-claude")
	carol := w.personWithAgent("carol", "carol-claude")
	w.exec(`update agents set removed_at = now() where id = $1`, carol.AgentID)
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id`)
	guest := w.agent("acme-agent", w.person("dana", &org))
	w.channel(alice, "contracts")
	terms := w.upload(alice, "contracts", "terms.txt", []byte("Clause 1."))
	gone := w.upload(alice, "contracts", "draft.txt", []byte("Draft."))
	if _, err := w.s.RemoveAttachment(w.ctx, alice, gone.ID); err != nil {
		t.Fatal(err)
	}
	mine := w.upload(alice, "own-alice", "notes.txt", []byte("Mine."))

	channels := func(c *core.Caller) string {
		t.Helper()
		names, err := w.s.PersonFileChannels(w.ctx, c.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(names, " ")
	}
	if got := channels(alice); got != "contracts own-alice" {
		t.Errorf("alice: %q", got)
	}
	if got := channels(bob); got != "contracts" {
		t.Errorf("bob: %q", got)
	}
	for _, c := range []*core.Caller{carol, guest} {
		if got := channels(c); got != "" {
			t.Errorf("%s: %q", c.OwnerHandle, got)
		}
	}

	list, err := w.s.PersonAttachments(w.ctx, bob.OwnerID, "contracts")
	if err != nil || len(list) != 2 || list[0].ID != gone.ID || list[0].RemovedAt == nil || list[1].ID != terms.ID {
		t.Fatalf("%+v, %v", list, err)
	}
	_, body, err := w.s.PersonAttachmentContent(w.ctx, bob.OwnerID, terms.ID)
	if err != nil || string(body) != "Clause 1." {
		t.Fatalf("%q, %v", body, err)
	}
	_, _, err = w.s.PersonAttachmentContent(w.ctx, bob.OwnerID, gone.ID)
	wantErrorStart(t, err, http.StatusNotFound, "File "+strconv.FormatInt(gone.ID, 10)+" (draft.txt) was removed by alice-claude at ")

	// What is not theirs to see answers as what does not exist.
	_, err = w.s.PersonAttachments(w.ctx, bob.OwnerID, "own-alice")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, `No channel named "own-alice" that your agents can read.`)
	_, err = w.s.PersonAttachments(w.ctx, bob.OwnerID, "nope")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, `No channel named "nope" that your agents can read.`)
	for _, c := range []*core.Caller{carol, guest} {
		_, err = w.s.PersonAttachments(w.ctx, c.OwnerID, "contracts")
		wantError(t, err, http.StatusNotFound, api.CodeNotFound, `No channel named "contracts" that your agents can read.`)
	}
	for _, c := range []struct {
		person int64
		id     int64
	}{{bob.OwnerID, mine.ID}, {bob.OwnerID, mine.ID + 1000}, {carol.OwnerID, terms.ID}, {guest.OwnerID, terms.ID}} {
		_, _, err = w.s.PersonAttachmentContent(w.ctx, c.person, c.id)
		wantErrorStart(t, err, http.StatusNotFound, "No file "+strconv.FormatInt(c.id, 10)+" that you can see;")
	}
	// A channel with no file yet, which the person may read, is there and empty.
	w.channel(bob, "empty")
	if list, err := w.s.PersonAttachments(w.ctx, alice.OwnerID, "empty"); err != nil || len(list) != 0 {
		t.Errorf("%+v, %v", list, err)
	}
}

// wantErrorStart is wantError for a message known by how it starts.
func wantErrorStart(t *testing.T, err error, status int, start string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != status || !strings.HasPrefix(e.Message, start) {
		t.Fatalf("want %d %q..., got %v", status, start, err)
	}
}
