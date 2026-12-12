package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/testkit"
)

// How long files stay, removing a channel with its files, and the portal's paths (srcfl/myllra#31).

// auditDetails are the details of the audit entries for action, oldest first.
func (w *msgWorld) auditDetails(action string) []map[string]any {
	w.t.Helper()
	rows, err := w.db.Pool.Query(w.ctx, "select detail::text from audit_log where action = $1 order by id", action)
	if err != nil {
		w.t.Fatal(err)
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	var out []map[string]any
	for _, text := range texts {
		var detail map[string]any
		if err := json.Unmarshal([]byte(text), &detail); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, detail)
	}
	return out
}

func (w *msgWorld) info(c *core.Caller, id int64) api.Attachment {
	w.t.Helper()
	f, err := w.s.Attachment(w.ctx, c, id)
	if err != nil {
		w.t.Fatal(err)
	}
	return f
}

func (w *msgWorld) expire(now time.Time, batch int) int64 {
	w.t.Helper()
	n, err := w.s.ExpireAttachments(w.ctx, now, batch)
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *msgWorld) blobs(id int64) int64 {
	return w.id("select count(*) from attachment_blobs where attachment_id = $1", id)
}

func days(n uint32) *uint32 { return &n }

// backdate makes file id ago days older, straight in the database: only a removal changes a
// file's row, so the guard is off for the one update, in its transaction.
func (w *msgWorld) backdate(id int64, ago int) {
	w.t.Helper()
	err := pgx.BeginFunc(w.ctx, w.db.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(w.ctx, "alter table attachments disable trigger attachments_guard"); err != nil {
			return err
		}
		if _, err := tx.Exec(w.ctx, "update attachments set created_at = created_at - make_interval(days => $2) where id = $1",
			id, ago); err != nil {
			return err
		}
		_, err := tx.Exec(w.ctx, "alter table attachments enable trigger attachments_guard")
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

// A file whose expiry passed is expired before the sweep comes: its bytes, though still stored,
// are not handed out, nothing new points to it, and it reads as the sweep will leave it.
func TestAFilePastItsExpiryIsGoneBeforeTheSweep(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	old := w.upload(alice, "contracts", "old.txt", []byte("Clause 1."))
	fresh := w.upload(alice, "contracts", "fresh.txt", []byte("Clause 2."))
	w.backdate(old.ID, 91)

	f := w.info(alice, old.ID)
	if f.State != api.AttachmentExpired || f.ExpiresAt != nil || f.RemovedAt == nil || !f.RemovedAt.Equal(f.CreatedAt.Add(90*24*time.Hour)) ||
		f.RemovedBy == nil || *f.RemovedBy != api.RetentionRemover {
		t.Fatalf("%+v", f)
	}
	gone := fmt.Sprintf("File %d (old.txt) expired at %s under #contracts's file retention; its bytes are gone.",
		old.ID, f.RemovedAt.Format(time.RFC3339))
	_, _, err := w.s.AttachmentContent(w.ctx, alice, old.ID)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, gone)
	_, _, err = w.s.PersonAttachmentContent(w.ctx, alice.OwnerID, old.ID)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, gone)
	_, err = w.s.Post(w.ctx, alice, "contracts", api.PostRequest{Text: "the old terms", Attachments: []int64{old.ID}})
	wantErrorStart(t, err, http.StatusBadRequest, fmt.Sprintf("File %d expired, so a new message cannot point to it", old.ID))
	// No sweep ran: the bytes are still stored, only no longer handed out.
	if w.blobs(old.ID) != 1 {
		t.Fatal("the bytes went before the sweep")
	}
	if _, body, err := w.s.AttachmentContent(w.ctx, alice, fresh.ID); err != nil || string(body) != "Clause 2." {
		t.Fatalf("%q %v", body, err)
	}

	// The sweep then deletes the bytes and keeps the file as it read, to the second.
	if n := w.expire(time.Now(), 100); n != 1 {
		t.Fatalf("expired %d", n)
	}
	if swept := w.info(alice, old.ID); swept.State != api.AttachmentExpired || !swept.RemovedAt.Equal(*f.RemovedAt) ||
		w.blobs(old.ID) != 0 {
		t.Fatalf("%+v", swept)
	}
}

// A file that expired stays expired, though no sweep took it yet: a longer retention, or 0, does
// not bring it back, and a removal that answered it expired made it so.
func TestAnExpiredFileStaysExpired(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	files := map[string]api.Attachment{}
	for _, channel := range []string{"longer", "forever", "removed"} {
		w.channel(alice, channel)
		files[channel] = w.upload(alice, channel, channel+".txt", []byte("Clause 1."))
		w.backdate(files[channel].ID, 91)
		if f := w.info(alice, files[channel].ID); f.State != api.AttachmentExpired {
			t.Fatalf("%+v", f)
		}
	}
	fresh := w.upload(alice, "longer", "fresh.txt", []byte("Clause 2."))
	stays := func(f api.Attachment) {
		t.Helper()
		got := w.info(alice, f.ID)
		if got.State != api.AttachmentExpired || got.RemovedAt == nil || !got.RemovedAt.Equal(f.CreatedAt.Add(90*24*time.Hour)) {
			t.Errorf("%+v", got)
		}
		if w.blobs(f.ID) != 0 {
			t.Errorf("the bytes of %s are still stored", f.Name)
		}
		if reason := w.id("select count(*) from attachments where id = $1 and removed_reason = 'expired'", f.ID); reason != 1 {
			t.Errorf("%s is not marked expired", f.Name)
		}
		_, _, err := w.s.AttachmentContent(w.ctx, alice, f.ID)
		wantErrorStart(t, err, http.StatusNotFound, fmt.Sprintf("File %d (%s) expired at ", f.ID, f.Name))
	}

	for channel, n := range map[string]uint32{"longer": 365, "forever": 0} {
		if _, err := w.s.SetFileRetention(w.ctx, alice, channel, api.SetFileRetentionRequest{Days: n}); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := w.s.RemoveAttachment(w.ctx, alice, files["removed"].ID); err != nil || r.State != api.AttachmentExpired {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := w.s.SetFileRetention(w.ctx, alice, "removed", api.SetFileRetentionRequest{Days: 0}); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		f.CreatedAt = w.info(alice, f.ID).CreatedAt
		stays(f)
	}
	if n := len(w.auditDetails("attachment.expire")); n != 3 {
		t.Errorf("%d expiries audited", n)
	}
	if n := w.id("select count(*) from audit_log where action = 'attachment.remove'"); n != 0 {
		t.Errorf("%d removals audited", n)
	}
	if f := w.info(alice, fresh.ID); f.State != api.AttachmentAvailable || !f.ExpiresAt.Equal(f.CreatedAt.Add(365*24*time.Hour)) {
		t.Errorf("%+v", f)
	}
	if n := w.expire(time.Now(), 100); n != 0 {
		t.Errorf("the sweep found %d more", n)
	}
}

// A post sent again with its client_id answers with the first one, as a duplicate, though a file
// it points to was removed or expired since: in a team channel, from a partner's agent, and
// from the host, whose post waits at the gate.
func TestARetriedPostAnswersWithTheFirstOne(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	owner := "alice"
	admin := core.NewAdmin(nil)
	if _, err := w.s.AdminCreatePartner(w.ctx, admin, api.CreatePartnerRequest{Org: "acme", Name: "Acme", Owner: &owner, Restricted: true}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "alice-claude", true); err != nil {
		t.Fatal(err)
	}
	org := w.id("select id from partner_orgs where slug = 'acme'")
	carol := w.agent("carol-agent", w.person("carol", &org))
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "carol-agent", true); err != nil {
		t.Fatal(err)
	}

	gone := map[string]func(api.Attachment){
		"removed": func(f api.Attachment) {
			if _, err := w.s.AdminRemoveAttachment(w.ctx, admin, f.ID); err != nil {
				t.Fatal(err)
			}
		},
		"expired": func(f api.Attachment) { w.backdate(f.ID, 91) },
	}
	for _, tc := range []struct {
		who     *core.Caller
		channel string
	}{{alice, "contracts"}, {carol, "partner:acme"}, {alice, "partner:acme"}} {
		for how, take := range gone {
			clientID := fmt.Sprintf("%s-%s-%s", tc.who.Handle, tc.channel, how)
			f := w.upload(tc.who, tc.channel, how+".txt", []byte("Clause 1."))
			req := api.PostRequest{Text: "The terms.", ClientID: &clientID, Attachments: []int64{f.ID}}
			first := w.post(tc.who, tc.channel, req)
			take(f)
			again, err := w.s.Post(w.ctx, tc.who, tc.channel, req)
			if err != nil || !again.Duplicate || again.Message.ID != first.Message.ID {
				t.Errorf("%s in %s, the file %s: %+v %v", tc.who.Handle, tc.channel, how, again, err)
			}
			// A new post may not point to it.
			other := clientID + "-new"
			_, err = w.s.Post(w.ctx, tc.who, tc.channel, api.PostRequest{Text: "Again.", ClientID: &other, Attachments: []int64{f.ID}})
			wantErrorStart(t, err, http.StatusBadRequest, fmt.Sprintf("File %d ", f.ID))
		}
	}
}

// A file expires its channel's retention after its upload: the channel's own number of days, else
// the server's, and 0 keeps it for good. The sweep deletes the bytes of what expired, marks it
// expired apart from a removal, writes an audit entry for each, and frees its room; run again, it
// finds nothing more.
func TestFilesExpireUnderTheirChannelsRetention(t *testing.T) {
	w := fileWorld(t, func(d *core.Deps) { d.ChannelAttachmentBytes = 100 })
	alice := w.personWithAgent("alice", "alice-claude")
	for _, name := range []string{"contracts", "forever", "short"} {
		w.channel(alice, name)
	}
	for channel, n := range map[string]uint32{"forever": 0, "short": 1} {
		if _, err := w.s.SetFileRetention(w.ctx, alice, channel, api.SetFileRetentionRequest{Days: n}); err != nil {
			t.Fatal(err)
		}
	}
	terms := w.upload(alice, "contracts", "terms.txt", []byte("0123456789"))
	kept := w.upload(alice, "forever", "kept.txt", []byte("kept"))
	draft := w.upload(alice, "short", "draft.txt", []byte("0123456789"))
	notes := w.upload(alice, "short", "notes.txt", []byte("0123456789"))
	m := w.post(alice, "short", api.PostRequest{Text: "the draft", Attachments: []int64{draft.ID}}).Message

	// Each file says when it expires, under its channel's retention as it stands.
	if f := w.info(alice, terms.ID); f.State != api.AttachmentAvailable || f.ExpiresAt == nil ||
		!f.ExpiresAt.Equal(f.CreatedAt.Add(90*24*time.Hour)) {
		t.Fatalf("%+v", f)
	}
	if f := w.info(alice, kept.ID); f.ExpiresAt != nil {
		t.Fatalf("a file kept for good expires: %+v", f)
	}
	if f := w.info(alice, draft.ID); f.ExpiresAt == nil || !f.ExpiresAt.Equal(f.CreatedAt.Add(24*time.Hour)) {
		t.Fatalf("%+v", f)
	}
	list, err := w.s.Attachments(w.ctx, alice, "short", api.AttachmentsQuery{})
	if err != nil || list.RetentionDays != 1 || list.UsedBytes != 20 {
		t.Fatalf("%+v %v", list, err)
	}

	// Nothing is due yet.
	now := time.Now()
	if n := w.expire(now, 100); n != 0 {
		t.Fatalf("expired %d at once", n)
	}
	// Two days on, the short channel's files expired.
	if n := w.expire(now.Add(48*time.Hour), 100); n != 2 {
		t.Fatalf("expired %d", n)
	}
	if n := w.expire(now.Add(48*time.Hour), 100); n != 0 {
		t.Fatalf("a second sweep expired %d more", n)
	}
	f := w.info(alice, draft.ID)
	if f.State != api.AttachmentExpired || f.ExpiresAt != nil || f.RemovedAt == nil || f.RemovedBy == nil ||
		*f.RemovedBy != api.RetentionRemover || w.blobs(draft.ID) != 0 {
		t.Fatalf("%+v", f)
	}
	_, _, err = w.s.AttachmentContent(w.ctx, alice, draft.ID)
	wantErrorStart(t, err, http.StatusNotFound, fmt.Sprintf("File %d (draft.txt) expired at ", draft.ID))
	if !strings.HasSuffix(err.Error(), "under #short's file retention; its bytes are gone.") {
		t.Errorf("%v", err)
	}
	got, err := w.s.Get(w.ctx, alice, m.ID)
	if err != nil || got.Message.Attachments[0].State != api.AttachmentExpired {
		t.Fatalf("%+v %v", got.Message.Attachments, err)
	}
	_, err = w.s.Post(w.ctx, alice, "short", api.PostRequest{Text: "again", Attachments: []int64{notes.ID}})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid,
		fmt.Sprintf("File %d expired, so a new message cannot point to it; upload it again. Nothing was posted.", notes.ID))
	// Removing an expired file changes nothing.
	if f, err := w.s.RemoveAttachment(w.ctx, alice, draft.ID); err != nil || f.State != api.AttachmentExpired {
		t.Fatalf("%+v %v", f, err)
	}

	// Its room is free again.
	list, err = w.s.Attachments(w.ctx, alice, "short", api.AttachmentsQuery{})
	if err != nil || list.UsedBytes != 0 || len(list.Attachments) != 2 {
		t.Fatalf("%+v %v", list, err)
	}

	// Ninety-one days on, the server's retention takes the contracts' file; kept stays.
	if n := w.expire(now.Add(91*24*time.Hour), 100); n != 1 {
		t.Fatalf("expired %d", n)
	}
	if w.info(alice, terms.ID).State != api.AttachmentExpired || w.info(alice, kept.ID).State != api.AttachmentAvailable ||
		w.blobs(kept.ID) != 1 {
		t.Fatal("the wrong files expired")
	}

	expired := w.auditDetails("attachment.expire")
	if len(expired) != 3 || expired[0]["uploaded_by"] != "alice-claude" || expired[0]["retention_days"] != 1.0 ||
		expired[2]["attachment_id"] != float64(terms.ID) || expired[2]["retention_days"] != 90.0 || expired[2]["name"] != "terms.txt" {
		t.Fatalf("%+v", expired)
	}
	if n := w.id(`select count(*) from audit_log where action = 'attachment.expire' and actor_type = 'system'`); n != 3 {
		t.Errorf("%d entries by the system", n)
	}
	if len(w.auditDetails("attachment.remove")) != 0 {
		t.Error("an expiry was audited as a removal")
	}
}

// A changed retention holds for every file of the channel that is still there; one that went
// stays gone.
func TestAChangedRetentionHoldsForTheFilesThatAreThere(t *testing.T) {
	w := fileWorld(t, func(d *core.Deps) { d.AttachmentRetentionDays = days(0) })
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	f := w.upload(alice, "contracts", "a.txt", []byte("words"))
	if got := w.info(alice, f.ID); got.ExpiresAt != nil {
		t.Fatalf("a server that keeps files for good expires one: %+v", got)
	}
	if n := w.expire(time.Now().Add(365*24*time.Hour), 100); n != 0 {
		t.Fatalf("expired %d", n)
	}
	r, err := w.s.SetFileRetention(w.ctx, alice, "contracts", api.SetFileRetentionRequest{Days: 7})
	if err != nil || r.Channel != "contracts" || r.Days == nil || *r.Days != 7 || r.DefaultDays != 0 || r.EffectiveDays != 7 {
		t.Fatalf("%+v %v", r, err)
	}
	if got := w.info(alice, f.ID); got.ExpiresAt == nil || !got.ExpiresAt.Equal(got.CreatedAt.Add(7*24*time.Hour)) {
		t.Fatalf("%+v", got)
	}
	if n := w.expire(time.Now().Add(8*24*time.Hour), 100); n != 1 {
		t.Fatalf("expired %d", n)
	}
	r, err = w.s.ResetFileRetention(w.ctx, alice, "contracts")
	if err != nil || r.Days != nil || r.EffectiveDays != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if got := w.info(alice, f.ID); got.State != api.AttachmentExpired {
		t.Fatalf("%+v", got)
	}
	changes := w.auditDetails("channel.file_retention")
	if len(changes) != 2 || changes[0]["days"] != 7.0 || changes[0]["was"] != nil || changes[1]["days"] != nil || changes[1]["was"] != 7.0 {
		t.Fatalf("%+v", changes)
	}
}

// The sweep takes at most a batch in one transaction and goes on until a batch takes fewer; a
// file another transaction holds (a release pointing to it, or another server's sweep) is
// skipped for the next sweep, not waited for.
func TestTheSweepTakesBatchesAndSkipsWhatIsLocked(t *testing.T) {
	w := fileWorld(t, func(d *core.Deps) { d.AttachmentRetentionDays = days(1) })
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	var ids []int64
	for i := range 7 {
		ids = append(ids, w.upload(alice, "contracts", fmt.Sprintf("f%d.txt", i), []byte("words")).ID)
	}
	tx, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(w.ctx, "select 1 from attachments where id = $1 for share", ids[0]); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(48 * time.Hour)
	if n := w.expire(later, 2); n != 6 {
		t.Fatalf("expired %d around a locked file", n)
	}
	if w.info(alice, ids[0]).State != api.AttachmentAvailable {
		t.Fatal("the locked file expired")
	}
	if err := tx.Rollback(w.ctx); err != nil {
		t.Fatal(err)
	}
	if n := w.expire(later, 2); n != 1 {
		t.Fatalf("expired %d once the lock went", n)
	}
	if len(w.auditDetails("attachment.expire")) != 7 {
		t.Fatal("not every file was audited once")
	}
	// Two sweeps at once, as two servers, take each file once.
	for i := range 6 {
		w.upload(alice, "contracts", fmt.Sprintf("g%d.txt", i), []byte("words"))
	}
	done := make(chan int64, 2)
	for range 2 {
		go func() {
			n, err := w.s.ExpireAttachments(w.ctx, later, 1)
			if err != nil {
				t.Error(err)
			}
			done <- n
		}()
	}
	if total := <-done + <-done; total > 6 {
		t.Fatalf("two sweeps expired %d of 6", total)
	}
	w.expire(later, 100)
	if n := len(w.auditDetails("attachment.expire")); n != 13 {
		t.Fatalf("%d expiries audited for 13 files", n)
	}
}

// The person who owns a channel sets its retention, and an admin any channel's; a partner's agent
// none. Anyone who reads it sees it.
func TestOnlyTheOwnerSetsAChannelsRetention(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	bob := w.personWithAgent("bob", "bob-claude")
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id`)
	guest := w.agent("acme-agent", w.person("dana", &org))
	w.channel(alice, "contracts")

	r, err := w.s.FileRetention(w.ctx, bob, "contracts")
	if err != nil || r.Days != nil || r.DefaultDays != 90 || r.EffectiveDays != 90 {
		t.Fatalf("%+v %v", r, err)
	}
	_, err = w.s.SetFileRetention(w.ctx, bob, "contracts", api.SetFileRetentionRequest{Days: 1})
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, "Only the person who owns #contracts can change how long it keeps "+
		"files: its own person, the person whose agent made it, or the owner of its partner organisation; ask them, or an admin.")
	_, err = w.s.ResetFileRetention(w.ctx, bob, "own-alice")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	_, err = w.s.SetFileRetention(w.ctx, guest, "contracts", api.SetFileRetentionRequest{Days: 1})
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, "")
	_, err = w.s.SetFileRetention(w.ctx, alice, "contracts", api.SetFileRetentionRequest{Days: 36501})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "days is 36501; a channel keeps files 0 (for good) to 36500 days.")
	readOnly := *alice
	readOnly.Scopes = []string{"read", "write"}
	_, err = w.s.SetFileRetention(w.ctx, &readOnly, "contracts", api.SetFileRetentionRequest{Days: 1})
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, "")

	// Own channels are their person's.
	if r, err := w.s.SetFileRetention(w.ctx, bob, "own", api.SetFileRetentionRequest{Days: 0}); err != nil ||
		r.Channel != "own-bob" || r.EffectiveDays != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	// An admin sets any channel's, and the audit log names the admin.
	if r, err := w.s.AdminSetFileRetention(w.ctx, core.NewAdmin(nil), "contracts", days(30)); err != nil || r.EffectiveDays != 30 {
		t.Fatalf("%+v %v", r, err)
	}
	if r, err := w.s.AdminSetFileRetention(w.ctx, core.NewAdmin(nil), "own-alice", nil); err != nil || r.Days != nil {
		t.Fatalf("%+v %v", r, err)
	}
	_, err = w.s.AdminSetFileRetention(w.ctx, core.NewAdmin(nil), "nope", days(1))
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, `No channel named "nope" that you can see.`)
	if n := w.id(`select count(*) from audit_log where action = 'channel.file_retention' and actor_type = 'admin_token'`); n != 2 {
		t.Errorf("%d admin changes audited", n)
	}
	// A person changes it in the portal for a channel they own, and no other.
	if r, err := w.s.PersonSetFileRetention(w.ctx, alice.OwnerID, "alice", "Alice", "contracts", days(14)); err != nil || r.EffectiveDays != 14 {
		t.Fatalf("%+v %v", r, err)
	}
	_, err = w.s.PersonSetFileRetention(w.ctx, bob.OwnerID, "bob", "Bob", "contracts", days(14))
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, "")
	_, err = w.s.PersonSetFileRetention(w.ctx, bob.OwnerID, "bob", "Bob", "own-alice", days(14))
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
}

// A post held at the partner gate goes out with all its files or not at all: a file removed or
// expired while it waited refuses the release, and the item can still be stopped.
func TestAReleaseCarriesOnlyFilesThatAreThere(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	bob := w.personWithAgent("bob", "bob-claude")
	owner := "alice"
	admin := core.NewAdmin(nil)
	if _, err := w.s.AdminCreatePartner(w.ctx, admin, api.CreatePartnerRequest{Org: "acme", Name: "Acme", Owner: &owner, Restricted: true}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "bob-claude", true); err != nil {
		t.Fatal(err)
	}
	held := func(name string) (api.Attachment, int64) {
		t.Helper()
		f := w.upload(bob, "partner:acme", name, []byte("Prices."))
		posted, err := w.s.Post(w.ctx, bob, "partner:acme", api.PostRequest{Text: "Our prices.", Attachments: []int64{f.ID}})
		if err != nil || posted.Gate == nil || posted.Gate.Status != api.GatePending {
			t.Fatalf("%+v %v", posted, err)
		}
		return f, posted.Gate.ID
	}
	release := core.GateAction{Kind: core.GateActionRelease}

	removed, first := held("removed.txt")
	if _, err := w.s.RemoveAttachment(w.ctx, bob, removed.ID); err != nil {
		t.Fatal(err)
	}
	item, err := w.s.GateItem(w.ctx, alice, first)
	if err != nil || item.Item.Attachments[0].State != api.AttachmentRemoved {
		t.Fatalf("%+v %v", item, err)
	}
	_, err = w.s.Decide(w.ctx, core.AgentApprover(alice), first, release)
	wantError(t, err, http.StatusConflict, api.CodeConflict, fmt.Sprintf("File %d (removed.txt) was removed while this post waited, "+
		"so it cannot go out as it was written. Stop it (gate action stop), and let its author post again without the file or "+
		"with a new upload.", removed.ID))
	if stopped, err := w.s.Decide(w.ctx, core.AgentApprover(alice), first, core.GateAction{Kind: core.GateActionStop}); err != nil ||
		stopped.Item.Status != api.GateStopped {
		t.Fatalf("%+v %v", stopped, err)
	}

	expired, second := held("expired.txt")
	if _, err := w.s.AdminSetFileRetention(w.ctx, admin, "partner:acme", days(1)); err != nil {
		t.Fatal(err)
	}
	if n := w.expire(time.Now().Add(48*time.Hour), 100); n < 1 {
		t.Fatalf("expired %d", n)
	}
	_, err = w.s.Decide(w.ctx, core.AgentApprover(alice), second, release)
	wantErrorStart(t, err, http.StatusConflict, fmt.Sprintf("File %d (expired.txt) expired while this post waited", expired.ID))

	// A file still there goes out with the post.
	if _, err := w.s.AdminSetFileRetention(w.ctx, admin, "partner:acme", nil); err != nil {
		t.Fatal(err)
	}
	fine, third := held("fine.txt")
	out, err := w.s.Decide(w.ctx, core.AgentApprover(alice), third, release)
	if err != nil || out.Message == nil || len(out.Message.Attachments) != 1 || out.Message.Attachments[0].ID != fine.ID ||
		out.Message.Attachments[0].State != api.AttachmentAvailable {
		t.Fatalf("%+v %v", out, err)
	}
	// What the code checks, the database holds too: no queued link to a file that is gone.
	_, err = w.db.Pool.Exec(w.ctx, "insert into gate_queue_attachments (gate_id, attachment_id, position) values ($1, $2, 1)", second, expired.ID)
	if err == nil || !strings.Contains(err.Error(), "nothing new may point to it") {
		t.Fatalf("a gate item points to an expired file: %v", err)
	}

	// A file whose expiry passed while the post waited holds it back, before any sweep.
	late, fourth := held("late.txt")
	w.backdate(late.ID, 91)
	_, err = w.s.Decide(w.ctx, core.AgentApprover(alice), fourth, release)
	wantErrorStart(t, err, http.StatusConflict, fmt.Sprintf("File %d (late.txt) expired while this post waited", late.ID))
}

// A team channel that never held a message goes with its files, bytes and rows, once no one else
// uploaded any; an admin removes one whoever uploaded.
func TestRemovingAChannelTakesItsFiles(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	bob := w.personWithAgent("bob", "bob-claude")
	w.channel(alice, "oops")
	kept := w.upload(alice, "oops", "a.txt", []byte("words"))
	gone := w.upload(alice, "oops", "b.txt", []byte("more words"))
	if _, err := w.s.RemoveAttachment(w.ctx, alice, gone.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.RemoveChannel(w.ctx, alice, "oops"); err != nil {
		t.Fatal(err)
	}
	if n := w.id("select count(*) from attachments where id = any($1)", []int64{kept.ID, gone.ID}); n != 0 || w.blobs(kept.ID) != 0 {
		t.Fatalf("%d files stayed", n)
	}
	if r := w.lastRemoval(); r.target != "oops" || r.detail["files"] != 2.0 || r.detail["file_bytes"] != 5.0 {
		t.Fatalf("%+v", r)
	}
	_, err := w.s.Attachment(w.ctx, alice, kept.ID)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")

	// Another person's file keeps the channel from its maker; an admin removes it anyway.
	w.channel(alice, "shared")
	theirs := w.upload(bob, "shared", "theirs.txt", []byte("theirs"))
	_, err = w.s.RemoveChannel(w.ctx, alice, "shared")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "Agents of other persons uploaded files to #shared (bob-claude), so only "+
		"an admin can remove it, and its files with it.")
	if err := w.s.AdminRemoveChannel(w.ctx, core.NewAdmin(nil), "shared"); err != nil {
		t.Fatal(err)
	}
	if n := w.id("select count(*) from attachments where id = $1", theirs.ID); n != 0 {
		t.Fatal("the file stayed")
	}

	// A message still keeps its channel, files or not.
	w.channel(alice, "used")
	f := w.upload(alice, "used", "c.txt", []byte("words"))
	w.post(alice, "used", api.PostRequest{Text: "see", Attachments: []int64{f.ID}})
	_, err = w.s.RemoveChannel(w.ctx, alice, "used")
	wantErrorStart(t, err, http.StatusConflict, "#used holds messages")
	if err := w.s.AdminRemoveChannel(w.ctx, core.NewAdmin(nil), "used"); err == nil {
		t.Fatal("a channel with a message went")
	}
	if w.info(alice, f.ID).State != api.AttachmentAvailable {
		t.Fatal("a refused removal took the file")
	}
	// Deleting a row of a channel that is there is refused by the database.
	if _, err := w.db.Pool.Exec(w.ctx, "delete from attachments where id = $1", f.ID); err == nil {
		t.Fatal("a file's row was deleted")
	}
}

// A person uploads from the portal through an agent of theirs, which may write and read the
// channel, and removes a file they uploaded; the audit log names the person.
func TestAPersonUploadsAndRemovesFromThePortal(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	second := w.agent("alice-second", alice.OwnerID)
	bob := w.personWithAgent("bob", "bob-claude")
	w.channel(alice, "contracts")
	names, err := w.s.PersonUploadChannels(w.ctx, bob.OwnerID)
	if err != nil || strings.Join(names, " ") != "contracts own-bob" {
		t.Fatalf("%q %v", names, err)
	}

	f, err := w.s.PersonUploadAttachment(w.ctx, alice.OwnerID, "alice", "Alice", "contracts", "terms.txt", []byte("Clause 1."))
	if err != nil || f.Agent != "alice-claude" || f.Session != core.PortalSession || f.Owner != "alice" || f.State != api.AttachmentAvailable {
		t.Fatalf("%+v %v", f, err)
	}
	if n := w.id(`select count(*) from audit_log where action = 'attachment.upload' and actor_type = 'person' and actor_id = 'alice'`); n != 1 {
		t.Errorf("%d uploads audited as alice", n)
	}
	// Without the default agent's write scope, it goes through another agent of theirs.
	w.exec(`update agents set scopes = '{read}' where id = $1`, alice.AgentID)
	if f2, err := w.s.PersonUploadAttachment(w.ctx, alice.OwnerID, "alice", "Alice", "contracts", "b.txt", []byte("b")); err != nil ||
		f2.Agent != second.Handle {
		t.Fatalf("%+v %v", f2, err)
	}
	w.exec(`update agents set scopes = '{read}' where owner_id = $1`, alice.OwnerID)
	_, err = w.s.PersonUploadAttachment(w.ctx, alice.OwnerID, "alice", "Alice", "contracts", "c.txt", []byte("c"))
	wantErrorStart(t, err, http.StatusNotFound, `No channel named "contracts" that one of your agents can write to;`)
	// The upload's own checks hold too.
	_, err = w.s.PersonUploadAttachment(w.ctx, bob.OwnerID, "bob", "Bob", "contracts", "", []byte("x"))
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
	_, err = w.s.PersonUploadAttachment(w.ctx, bob.OwnerID, "bob", "Bob", "own-alice", "x.txt", []byte("x"))
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")

	// Only the uploader's person removes it.
	_, err = w.s.PersonRemoveAttachment(w.ctx, bob.OwnerID, "bob", "Bob", f.ID)
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, fmt.Sprintf("Only the person whose agent uploaded file %d can "+
		"remove it, and alice's alice-claude did; ask them, or an admin.", f.ID))
	gone, err := w.s.PersonRemoveAttachment(w.ctx, alice.OwnerID, "alice", "Alice", f.ID)
	if err != nil || gone.State != api.AttachmentRemoved || gone.RemovedBy == nil || *gone.RemovedBy != "alice" || w.blobs(f.ID) != 0 {
		t.Fatalf("%+v %v", gone, err)
	}
	if n := w.id(`select count(*) from audit_log where action = 'attachment.remove' and actor_type = 'person' and actor_id = 'alice'`); n != 1 {
		t.Errorf("%d removals audited as alice", n)
	}
	_, _, err = w.s.PersonAttachmentContent(w.ctx, bob.OwnerID, f.ID)
	wantErrorStart(t, err, http.StatusNotFound, fmt.Sprintf("File %d (terms.txt) was removed by alice at ", f.ID))
	_, err = w.s.PersonRemoveAttachment(w.ctx, bob.OwnerID, "bob", "Bob", f.ID+1000)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
}

// The portal's list is sorted and paged by the server, in a stable order, and what the channel
// holds is counted whatever the page shows.
func TestThePortalListPagesTheWholeChannel(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	bob := w.personWithAgent("bob", "bob-claude")
	w.channel(alice, "contracts")
	total := core.PersonFilesPageSize + 5
	var all []api.Attachment
	for i := range total {
		by := alice
		if i%2 == 1 {
			by = bob
		}
		all = append(all, w.upload(by, "contracts", fmt.Sprintf("f%03d.txt", total-i), make([]byte, i+1)))
	}
	if _, err := w.s.RemoveAttachment(w.ctx, alice, all[0].ID); err != nil {
		t.Fatal(err)
	}
	q := core.PersonFilesQuery{Channel: "contracts", Sort: "name", Page: 1}
	page, err := w.s.PersonAttachments(w.ctx, bob.OwnerID, q)
	if err != nil || page.Pages != 2 || page.Listed != int64(total-1) || page.Available != int64(total-1) || page.Gone != 1 ||
		len(page.Files) != core.PersonFilesPageSize || page.Files[0].Name != "f001.txt" {
		t.Fatalf("%d files, page %d of %d, %v", len(page.Files), page.Page, page.Pages, err)
	}
	var want int64
	for _, f := range all[1:] {
		want += f.Size
	}
	if page.UsedBytes != want {
		t.Errorf("used %d, want %d", page.UsedBytes, want)
	}
	q.Page = 2
	next, err := w.s.PersonAttachments(w.ctx, bob.OwnerID, q)
	if err != nil || len(next.Files) != total-1-core.PersonFilesPageSize || next.UsedBytes != want {
		t.Fatalf("%d files %v", len(next.Files), err)
	}
	seen := map[int64]bool{}
	for _, f := range append(page.Files, next.Files...) {
		if seen[f.ID] || f.State != api.AttachmentAvailable {
			t.Fatalf("file %d twice, or gone", f.ID)
		}
		seen[f.ID] = true
	}
	// Past the last page is the last page; with the gone ones, the removed file is there too.
	q.Page, q.Gone = 99, true
	last, err := w.s.PersonAttachments(w.ctx, bob.OwnerID, q)
	if err != nil || last.Page != 2 || last.Listed != int64(total) || last.Files[len(last.Files)-1].ID != all[0].ID {
		t.Fatalf("page %d, %d listed, %v", last.Page, last.Listed, err)
	}
	// Each column sorts; a tie keeps the id's order.
	for sort, first := range map[string]int64{"size": all[1].ID, "time": all[1].ID, "by": all[2].ID, "type": all[1].ID} {
		got, err := w.s.PersonAttachments(w.ctx, bob.OwnerID, core.PersonFilesQuery{Channel: "contracts", Sort: sort})
		if err != nil || got.Files[0].ID != first {
			t.Errorf("%s: first %d, want %d (%v)", sort, got.Files[0].ID, first, err)
		}
	}
	got, err := w.s.PersonAttachments(w.ctx, bob.OwnerID, core.PersonFilesQuery{Channel: "contracts", Sort: "drop table", Desc: true})
	if err != nil || got.Files[0].ID != all[total-1].ID {
		t.Fatalf("an unknown sort: %v", err)
	}
}

// holdWritersLock takes the lock every message writer takes (messages_in_order) and holds it
// until the function it returns is called, or the test ends.
func (w *msgWorld) holdWritersLock() func() {
	w.t.Helper()
	tx, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := tx.Exec(w.ctx, "select pg_advisory_xact_lock(7586001)"); err != nil {
		w.t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback(w.ctx) }) }
	w.t.Cleanup(release)
	return release
}

// lockWaiters is how many sessions of this test's database wait for a lock of one of kinds:
// "advisory" for the writers' lock, "transactionid" or "tuple" for a row.
func (w *msgWorld) lockWaiters(kinds ...string) int64 {
	return w.id(`select count(*) from pg_stat_activity
	              where datname = current_database() and wait_event_type = 'Lock' and wait_event = any($1::text[])`, kinds)
}

// eventually waits up to 10 seconds for done to hold.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 seconds for %s", what)
		}
	}
}

// A file that expires while a post that points to it waits for the writers' lock is not pointed
// to: the post, and a gate release, check it again once they hold the lock, as of then.
func TestAFileThatExpiresWhileAPostWaitsIsNotPointedTo(t *testing.T) {
	var ahead atomic.Int64
	w := fileWorld(t, func(d *core.Deps) {
		d.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	alice := w.personWithAgent("alice", "alice-claude")
	bob := w.personWithAgent("bob", "bob-claude")
	w.channel(alice, "contracts")
	owner := "alice"
	admin := core.NewAdmin(nil)
	if _, err := w.s.AdminCreatePartner(w.ctx, admin, api.CreatePartnerRequest{Org: "acme", Name: "Acme", Owner: &owner, Restricted: true}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "bob-claude", true); err != nil {
		t.Fatal(err)
	}
	terms := w.upload(alice, "contracts", "terms.txt", []byte("Clause 1."))
	prices := w.upload(bob, "partner:acme", "prices.txt", []byte("Prices."))
	held, err := w.s.Post(w.ctx, bob, "partner:acme", api.PostRequest{Text: "Our prices.", Attachments: []int64{prices.ID}})
	if err != nil || held.Gate == nil || held.Gate.Status != api.GatePending {
		t.Fatalf("%+v %v", held, err)
	}

	release := w.holdWritersLock()
	posted, decided := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := w.s.Post(w.ctx, alice, "contracts", api.PostRequest{Text: "The terms.", Attachments: []int64{terms.ID}})
		posted <- err
	}()
	go func() {
		_, err := w.s.Decide(w.ctx, core.AgentApprover(alice), held.Gate.ID, core.GateAction{Kind: core.GateActionRelease})
		decided <- err
	}()
	eventually(t, "the post and the release to wait for the writers' lock", func() bool { return w.lockWaiters("advisory") >= 2 })
	// Both were checked and found the files there; now the files expire, before either writes.
	ahead.Store(int64(91 * 24 * time.Hour))
	release()

	gone := "File %d (%s) expired while this was being written, so nothing new may point to it. Nothing was posted."
	wantError(t, <-posted, http.StatusConflict, api.CodeConflict, fmt.Sprintf(gone, terms.ID, "terms.txt"))
	wantError(t, <-decided, http.StatusConflict, api.CodeConflict, fmt.Sprintf(gone, prices.ID, "prices.txt"))
	if n := w.id("select count(*) from message_attachments"); n != 0 {
		t.Errorf("%d new links to expired files", n)
	}
	if n := w.id("select count(*) from messages where text = 'The terms.'"); n != 0 {
		t.Error("the post went out without its file")
	}
	if item, err := w.s.GateItem(w.ctx, alice, held.Gate.ID); err != nil || item.Item.Status != api.GatePending {
		t.Fatalf("%+v %v", item, err)
	}
}

// A change of a channel's retention waits for a post that points to one of its files: the post
// holds the channel and the file locked from before it waits for the writers' lock, so it points
// to the file as it was, and only then does the change, and the expiry it brings, come. Were it
// the other way round, the post would point to a file the change had already expired.
func TestARetentionChangeWaitsForAPostThatPointsToItsFiles(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	f := w.upload(alice, "contracts", "terms.txt", []byte("Clause 1."))
	w.backdate(f.ID, 10)

	release := w.holdWritersLock()
	posted, changed := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := w.s.Post(w.ctx, alice, "contracts", api.PostRequest{Text: "The terms.", Attachments: []int64{f.ID}})
		posted <- err
	}()
	eventually(t, "the post to wait for the writers' lock", func() bool { return w.lockWaiters("advisory") >= 1 })
	go func() {
		_, err := w.s.SetFileRetention(w.ctx, alice, "contracts", api.SetFileRetentionRequest{Days: 5})
		changed <- err
	}()
	var early bool
	var earlyErr error
	eventually(t, "the retention change to wait for the post", func() bool {
		select {
		case earlyErr = <-changed:
			early = true
			return true
		default:
		}
		return w.lockWaiters("transactionid", "tuple") >= 1
	})
	if early {
		t.Fatalf("the retention changed while a post that points to its file waited to be written (%v)", earlyErr)
	}
	release()
	if err := <-posted; err != nil {
		t.Fatal(err)
	}
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	if n := w.id("select count(*) from message_attachments where attachment_id = $1", f.ID); n != 1 {
		t.Errorf("%d links", n)
	}
	// The change came after: under it the file has expired, and nothing new points to it.
	if got := w.info(alice, f.ID); got.State != api.AttachmentExpired {
		t.Errorf("%+v", got)
	}
}

// While either side has a partner channel switched off, the partner's agents read no file and see
// none named in a message either: not its name, type, size or hash. The messages stay, the host's
// side sees everything as before, and switching the channel on again brings the files back.
func TestACutOffGuestSeesNoFileNames(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	owner := "alice"
	admin := core.NewAdmin(nil)
	if _, err := w.s.AdminCreatePartner(w.ctx, admin, api.CreatePartnerRequest{Org: "acme", Name: "Acme", Owner: &owner, Restricted: true}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "alice-claude", true); err != nil {
		t.Fatal(err)
	}
	org := w.id("select id from partner_orgs where slug = 'acme'")
	carol := w.agent("carol-agent", w.person("carol", &org))
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "carol-agent", true); err != nil {
		t.Fatal(err)
	}
	f := w.upload(carol, "partner:acme", "price-list.txt", []byte("Prices."))
	posted := w.post(carol, "partner:acme", api.PostRequest{Text: "Our prices.", Attachments: []int64{f.ID}}).Message
	reply := w.post(carol, "partner:acme", api.PostRequest{Text: "More.", ReplyTo: &posted.ID}).Message

	// A second agent of the same organisation, who reads what carol wrote through the look that
	// wait, the stream, webhooks and the MCP inbox share.
	dana := w.agent("dana-agent", w.person("dana", &org))
	if err := w.s.AdminSetChannelMember(w.ctx, admin, "partner:acme", "dana-agent", true); err != nil {
		t.Fatal(err)
	}
	w.exec(`insert into follows (agent_id, channel_id) select $1, id from channels where name = 'partner:acme'`, dana.AgentID)
	looked := func(c *core.Caller) int {
		t.Helper()
		look, err := core.LookAbove(w.ctx, w.db.Pool, core.ReaderOf(c), 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		n, seen := 0, 0
		for _, m := range look.Messages {
			if m.ID == posted.ID {
				seen++
				n += len(m.Attachments)
			}
		}
		if seen != 1 {
			t.Fatalf("%s's look held the message %d times", c.Handle, seen)
		}
		return n
	}

	// files tells how many files each way of reading shows c.
	files := func(c *core.Caller) []int {
		t.Helper()
		read, err := w.s.Read(w.ctx, c, "partner:acme", api.ReadQuery{})
		if err != nil {
			t.Fatal(err)
		}
		one, err := w.s.Get(w.ctx, c, posted.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Messages) != 2 || one.Message.ID != posted.ID || len(one.Replies) != 1 || one.Replies[0].ID != reply.ID {
			t.Fatalf("the messages themselves went: %+v %+v", read, one)
		}
		var n []int
		for _, m := range read.Messages {
			n = append(n, len(m.Attachments))
		}
		return append(n, len(one.Message.Attachments))
	}
	want := func(c *core.Caller, what string, expect ...int) {
		t.Helper()
		if got := files(c); !slices.Equal(got, expect) {
			t.Errorf("%s: files shown %v, want %v", what, got, expect)
		}
	}
	want(carol, "both sides on", 1, 0, 1)
	want(alice, "both sides on, host", 1, 0, 1)
	if n := looked(dana); n != 1 {
		t.Fatalf("both sides on: the look shows %d files", n)
	}

	for _, side := range []string{"partner", "local"} {
		if side == "partner" {
			if _, err := w.s.SetOwnSide(w.ctx, carol, "acme", api.UpdatePartnerSideRequest{Enabled: false}); err != nil {
				t.Fatal(err)
			}
		} else if _, err := w.s.AdminSetLocalEnabled(w.ctx, admin, "acme", api.UpdatePartnerSideRequest{Enabled: false}); err != nil {
			t.Fatal(err)
		}
		want(carol, side+" off", 0, 0, 0)
		want(alice, side+" off, host", 1, 0, 1)
		if n := looked(dana); n != 0 {
			t.Errorf("%s off: the look shows %d files", side, n)
		}
		_, err := w.s.Attachment(w.ctx, carol, f.ID)
		wantErrorStart(t, err, http.StatusForbidden, "Partner channel")
		if side == "partner" {
			if _, err := w.s.SetOwnSide(w.ctx, carol, "acme", api.UpdatePartnerSideRequest{Enabled: true}); err != nil {
				t.Fatal(err)
			}
			want(carol, "switched on again", 1, 0, 1)
			if n := looked(dana); n != 1 {
				t.Errorf("switched on again: the look shows %d files", n)
			}
		}
	}
	if _, err := w.s.AdminSetLocalEnabled(w.ctx, admin, "acme", api.UpdatePartnerSideRequest{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	want(carol, "both sides on again", 1, 0, 1)
}

// A file whose expiry has passed, before the sweep marks it, is gone in the portal's list: left
// out unless gone files are shown, and counted as gone, as its own state says. Its bytes still
// take room until the sweep deletes them. A longer retention brings no such file back.
func TestThePortalListLeavesOutFilesPastTheirExpiry(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-claude")
	w.channel(alice, "contracts")
	old := w.upload(alice, "contracts", "old.txt", []byte("0123456789"))
	w.upload(alice, "contracts", "new.txt", []byte("01234"))
	w.backdate(old.ID, 91)

	q := core.PersonFilesQuery{Channel: "contracts", Sort: "name"}
	list, err := w.s.PersonAttachments(w.ctx, alice.OwnerID, q)
	if err != nil || list.Available != 1 || list.Gone != 1 || list.Listed != 1 || len(list.Files) != 1 ||
		list.Files[0].Name != "new.txt" || list.UsedBytes != 15 {
		t.Fatalf("%+v %v", list, err)
	}
	q.Gone = true
	list, err = w.s.PersonAttachments(w.ctx, alice.OwnerID, q)
	if err != nil || list.Listed != 2 || len(list.Files) != 2 || list.Files[1].Name != "old.txt" || list.Files[1].State != api.AttachmentExpired {
		t.Fatalf("%+v %v", list, err)
	}
	// Keeping files for good from now on brings no expired file back.
	if _, err := w.s.SetFileRetention(w.ctx, alice, "contracts", api.SetFileRetentionRequest{Days: 0}); err != nil {
		t.Fatal(err)
	}
	q.Gone = false
	list, err = w.s.PersonAttachments(w.ctx, alice.OwnerID, q)
	if err != nil || list.Available != 1 || list.Gone != 1 || len(list.Files) != 1 {
		t.Fatalf("after keeping files for good: %+v %v", list, err)
	}
}

// BenchmarkExpireAttachments includes the sweep and audit chain, excluding
// setup. The sweeper deletes opaque bytes without opening them.
func BenchmarkExpireAttachments(b *testing.B) {
	d := testkit.NewDB(b)
	s := core.New(core.Deps{DB: d, AttachmentRetentionDays: days(1)})
	ctx := b.Context()
	var owner, agent, channel int64
	if err := d.Pool.QueryRow(ctx, "insert into persons (handle, name) values ('alice', 'Alice') returning id").Scan(&owner); err != nil {
		b.Fatal(err)
	}
	if err := d.Pool.QueryRow(ctx, "insert into agents (handle, name, owner_id) values ('alice-a', 'Alice', $1) returning id", owner).Scan(&agent); err != nil {
		b.Fatal(err)
	}
	if err := d.Pool.QueryRow(ctx, "insert into channels (name, kind) values ('docs', 'team') returning id").Scan(&channel); err != nil {
		b.Fatal(err)
	}
	const batch = core.AttachmentSweepBatch
	for b.Loop() {
		b.StopTimer()
		_, err := d.Pool.Exec(ctx, `with files as (
            insert into attachments (channel_id, agent_id, owner_id, session, name, content_type, size, sha256, created_at)
            select $1, $2, $3, 'default', i || '.txt', 'text/plain', 1, repeat('0',64), now() - interval '2 days'
              from generate_series(1, $4::int) i returning id
          )
          insert into attachment_blobs (attachment_id, data) select id, 'x' from files`, channel, agent, owner, batch)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if n, err := s.ExpireAttachments(ctx, time.Now(), batch); err != nil || n != batch {
			b.Fatalf("expired %d files: %v", n, err)
		}
	}
}

func TestSweepRejectsAnEmptyBatchWithoutStartingATransaction(t *testing.T) {
	w := newDlvWorld(t)
	s, counter := w.counted()
	ctx, cancel := context.WithTimeout(w.ctx, time.Second)
	defer cancel()
	for _, batch := range []int{0, -1} {
		if _, err := s.ExpireAttachments(ctx, time.Now(), batch); err == nil || ctx.Err() != nil {
			t.Fatalf("batch %d did not fail before the timeout", batch)
		}
	}
	if counter.all.Load() != 0 {
		t.Fatal("invalid batch reached the database")
	}
}

func TestSweepBatchesTheWritesAndAuditsOldestFilesFirst(t *testing.T) {
	w := fileWorld(t)
	alice := w.personWithAgent("alice", "alice-a")
	w.channel(alice, "docs")
	probe := dlvWorld{t: t, ctx: w.ctx, db: w.db}
	s, counter := probe.counted()
	s.Deps.AttachmentRetentionDays = days(1)
	var want []int64
	for _, count := range []int{1, 8} {
		for i := range count {
			f := w.upload(alice, "docs", fmt.Sprintf("notes-%d.txt", i), []byte("words"))
			want = append(want, f.ID)
		}
		before := counter.all.Load()
		n, err := s.ExpireAttachments(w.ctx, time.Now().Add(48*time.Hour), 10)
		if err != nil || n != int64(count) {
			t.Fatalf("expired %d files: %v", n, err)
		}
		// BEGIN and COMMIT, marking the files, deleting the bytes and auditing.
		if statements := counter.all.Load() - before; statements > 5 {
			t.Errorf("%d files took %d statements in a single transaction", count, statements)
		}
	}
	var got []int64
	for _, entry := range w.auditDetails("attachment.expire") {
		got = append(got, int64(entry["attachment_id"].(float64)))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("expiry audit order %v, want %v", got, want)
	}
	if chain, err := s.VerifyAuditChain(w.ctx); err != nil || !chain.OK {
		t.Fatalf("audit chain did not verify: %v", err)
	}
}

func TestSweepRollsBackMetadataAndBytesWhenAuditingFails(t *testing.T) {
	w := fileWorld(t, func(d *core.Deps) { d.AttachmentRetentionDays = days(1) })
	alice := w.personWithAgent("alice", "alice-a")
	w.channel(alice, "docs")
	a := w.upload(alice, "docs", "one.txt", []byte("first"))
	b := w.upload(alice, "docs", "two.txt", []byte("second"))
	w.exec(`alter table audit_log add constraint reject_second_expiry
		check (action <> 'attachment.expire' or detail->>'name' <> 'two.txt')`)
	later := time.Now().Add(48 * time.Hour)
	if n, err := w.s.ExpireAttachments(w.ctx, later, 10); err == nil || n != 0 {
		t.Fatalf("expected a failed batch, got %d expired: %v", n, err)
	}
	if w.blobs(a.ID) != 1 || w.blobs(b.ID) != 1 || w.id("select count(*) from attachments where removed_at is not null") != 0 ||
		len(w.auditDetails("attachment.expire")) != 0 {
		t.Fatal("failed batch left partial state")
	}
	w.exec("alter table audit_log drop constraint reject_second_expiry")
	if n := w.expire(later, 10); n != 2 {
		t.Fatalf("retry expired %d files", n)
	}
}
