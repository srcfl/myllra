package core

// Asks to people (ops/person_asks.rs): an ask that names a person waits for that person. An
// agent's done posts its answer and leaves it open; only the person closes it, by acking it in
// /portal, their own browser. SPEC.md, "Asks to people", gives the rules.
//
// An OAuth access token is never the person: the command line (myllra login --oauth) and MCP
// agents hold those too. So the ack is a portal form and nothing else.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/version"
)

// maxAwaitingListed is the most asks the portal lists for one person.
const maxAwaitingListed int64 = 100

const (
	// awaitingAsksSQL is the open asks that wait for person $1, newest first, at most $2,
	// whatever channel they are in: the person was addressed, so they may read what addressed
	// them. With the reply an agent answered each with, that agent, and the reply's text: the
	// person may see no channel the ask is in.
	awaitingAsksSQL = `select m.id, ch.name as channel,
                coalesce(a.handle, 'hook:' || h.name, '?') as author,
                m.created_at, m.text, cl.answer_id, ca.handle as answered_by,
                ans.text as answer_text, coalesce(ans.redacted_at is not null, false)
                    as answer_redacted
           from messages m
           join channels ch on ch.id = m.channel_id
           left join agents a on a.id = m.agent_id
           left join hooks h on h.id = m.hook_id
           left join claims cl on cl.message_id = m.id
           left join agents ca on ca.id = cl.agent_id and cl.answer_id is not null
           left join messages ans on ans.id = cl.answer_id
          where m.mention_persons @> array[$1::bigint]
            and m.waits_for_person and m.redacted_at is null
            and not ` + ClosedSQL + `
          order by m.id desc
          limit $2`

	// lockAckedAskSQL locks ask $1 for an ack by person $2, which it must name: the same lock an
	// agent's done takes first (LockAsk), so the two never cross.
	lockAckedAskSQL = `select m.ask, (m.redacted_at is not null) as redacted, m.waits_for_person,
                ch.name as channel
           from messages m join channels ch on ch.id = m.channel_id
          where m.id = $1 and m.mention_persons @> array[$2::bigint]
            for no key update of m`
	lockAckedClaimSQL = `select (done_at is not null) as done, (answered_at is not null) as answered, answer_id
           from claims where message_id = $1 for update`
	insertAckSQL = `insert into person_acks (message_id, person_id) values ($1, $2)
         on conflict (message_id) do nothing
         returning message_id`
	// ackAnsweredSQL makes an agent's answer the outcome of the ask a person acked.
	ackAnsweredSQL = `update claims
                    set done_at = now(), outcome_id = answer_id,
                        expires_at = greatest(expires_at, now())
                  where message_id = $1`
	// ackUnansweredSQL drops a claim no agent answered: the person closed the ask first.
	ackUnansweredSQL = `delete from claims
                  where message_id = $1 and done_at is null and answered_at is null`

	notifyURLSQL    = "select notify_url from persons where id = $1"
	setNotifyURLSQL = "update persons set notify_url = $1 where id = $2"

	// askNotesSQL is whom a new ask $1 waits for that has a notify address: the channel is null
	// for a restricted or own channel, whose name stays inside Myllra.
	askNotesSQL = `select p.handle as person, p.notify_url as url,
                case when ch.kind = 'own' or ch.restricted then null else ch.name end as channel,
                coalesce(a.handle, 'hook:' || h.name, '?') as author
           from messages m
           join channels ch on ch.id = m.channel_id
           left join agents a on a.id = m.agent_id
           left join hooks h on h.id = m.hook_id
           join persons p on p.id = any(m.mention_persons)
          where m.id = $1 and m.waits_for_person
            and p.partner_org_id is null and p.removed_at is null
            and p.notify_url is not null`
)

// AwaitingAsk is an open ask that waits for a person, as the portal shows it to them. It holds
// the ask's text and the answer's, so it never goes to a log whole.
type AwaitingAsk struct {
	ID        int64
	Channel   string
	Author    string
	CreatedAt time.Time
	Text      string
	// AnswerID, AnsweredBy and AnswerText are the reply an agent answered the ask with, that
	// agent, and the reply's text: the person may see no channel the ask is in, so the portal
	// shows it. AnswerText is empty when the reply was redacted.
	AnswerID       *int64
	AnsweredBy     *string
	AnswerText     *string
	AnswerRedacted bool
}

// String keeps the ask's and the answer's text out of every log line.
func (a AwaitingAsk) String() string { return fmt.Sprintf("AwaitingAsk(%d, [text hidden])", a.ID) }

// LogValue keeps the ask's and the answer's text out of every structured log line.
func (a AwaitingAsk) LogValue() slog.Value { return slog.StringValue(a.String()) }

// AwaitingAsks lists the open asks that wait for person, newest first and at most 100, whatever
// channel they are in.
func (s *Service) AwaitingAsks(ctx context.Context, personID int64) ([]AwaitingAsk, error) {
	rows, err := s.DB.Pool.Query(ctx, awaitingAsksSQL, personID, maxAwaitingListed)
	if err != nil {
		return nil, fmt.Errorf("list the asks that wait for person %d: %w", personID, err)
	}
	asks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AwaitingAsk, error) {
		var a AwaitingAsk
		err := row.Scan(&a.ID, &a.Channel, &a.Author, &a.CreatedAt, &a.Text,
			&a.AnswerID, &a.AnsweredBy, &a.AnswerText, &a.AnswerRedacted)
		a.CreatedAt = a.CreatedAt.UTC()
		return a, err
	})
	if err != nil {
		return nil, fmt.Errorf("list the asks that wait for person %d: %w", personID, err)
	}
	return asks, nil
}

// AckAsk is POST /portal/asks/{id}/ack: the person closes an ask that names them. With an
// agent's answer, that answer becomes the outcome; without one, an open claim goes away. Written
// to the audit log as the person.
func (s *Service) AckAsk(ctx context.Context, personID int64, personHandle, personName string, id int64) error {
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var ask struct {
			ask, redacted, waitsForPerson bool
			channel                       string
		}
		err := tx.QueryRow(ctx, lockAckedAskSQL, id, personID).Scan(&ask.ask, &ask.redacted, &ask.waitsForPerson, &ask.channel)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound(fmt.Sprintf("No message %d that names you; you can ack only an ask that names you.", id))
		}
		if err != nil {
			return fmt.Errorf("lock ask %d for an ack: %w", id, err)
		}
		if !ask.ask || ask.redacted {
			return apierr.NotAnAsk()
		}
		if !ask.waitsForPerson {
			return apierr.Conflict(fmt.Sprintf("Ask %d was posted before asks waited for people; an agent's done closes it, so "+
				"there is nothing to ack.", id))
		}

		var claim struct {
			found, done, answered bool
			answerID              *int64
		}
		err = tx.QueryRow(ctx, lockAckedClaimSQL, id).Scan(&claim.done, &claim.answered, &claim.answerID)
		switch {
		case err == nil:
			claim.found = true
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("lock the claim of ask %d for an ack: %w", id, err)
		}
		if claim.done {
			return apierr.Conflict(fmt.Sprintf("Ask %d is already closed; there is nothing to ack.", id))
		}
		var acked int64
		err = tx.QueryRow(ctx, insertAckSQL, id, personID).Scan(&acked)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.Conflict(fmt.Sprintf("Ask %d is already acked; there is nothing more to do.", id))
		}
		if err != nil {
			return fmt.Errorf("ack ask %d: %w", id, err)
		}

		var answerID *int64
		switch {
		case claim.answered:
			if _, err := tx.Exec(ctx, ackAnsweredSQL, id); err != nil {
				return fmt.Errorf("close the answered ask %d: %w", id, err)
			}
			answerID = claim.answerID
		case claim.found:
			// Someone held it and had not answered: the person closed it first.
			if _, err := tx.Exec(ctx, ackUnansweredSQL, id); err != nil {
				return fmt.Errorf("drop the claim on ask %d: %w", id, err)
			}
		}
		return WriteAudit(ctx, tx, PersonActor(personHandle, personName), "ask.person_ack", strconv.FormatInt(id, 10),
			map[string]any{"ask_id": id, "channel": ask.channel, "answer_id": answerID})
	})
}

// NotifyHost is the person's notify address as the portal shows it: its host, or nil when none
// is set.
func (s *Service) NotifyHost(ctx context.Context, personID int64) (*string, error) {
	var addr *string
	if err := s.DB.Pool.QueryRow(ctx, notifyURLSQL, personID).Scan(&addr); err != nil {
		return nil, fmt.Errorf("read the notify address of person %d: %w", personID, err)
	}
	if addr == nil {
		return nil, nil
	}
	host := MaskedURL(*addr)
	return &host, nil
}

// SetNotifyURL is POST /portal/notify: sets the person's notify address, or clears it when url
// is empty. The address follows the rules of a webhook's (egress.CheckURL), and is stored as
// given. Written to the audit log with its host only.
func (s *Service) SetNotifyURL(ctx context.Context, personID int64, personHandle, personName, url string) error {
	addr := strings.TrimSpace(url)
	var stored, host *string
	action := "person.notify_url_cleared"
	if addr != "" {
		if _, err := egress.CheckURL(addr, s.WebhooksLocal, egress.Notify); err != nil {
			return refusedAddress(err)
		}
		masked := MaskedURL(addr)
		stored, host, action = &addr, &masked, "person.notify_url_set"
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, setNotifyURLSQL, stored, personID); err != nil {
			return fmt.Errorf("set the notify address of person %d: %w", personID, err)
		}
		return WriteAudit(ctx, tx, PersonActor(personHandle, personName), action, personHandle,
			map[string]any{"host": host})
	})
}

// refusedAddress is 400 invalid for an address egress.CheckURL refused, with its sentence.
func refusedAddress(err error) error {
	var known *apierr.Error
	if errors.As(err, &known) {
		return known
	}
	return apierr.Invalid(err.Error())
}

// askNote is one note about a new ask, for one person. It holds their notify address, which may
// hold a token, so it is never logged whole.
type askNote struct {
	person, url, author string
	// channel is nil for a restricted or own channel.
	channel *string
}

// String keeps the address out of every log line.
func (n askNote) String() string { return "askNote(" + n.person + ", [address hidden])" }

// LogValue keeps the address out of every structured log line.
func (n askNote) LogValue() slog.Value { return slog.StringValue(n.String()) }

// NotifyNewAsk tells each person a new ask waits for, who has a notify address, that it does:
// one post each, in the background, with the ask's id, its author, the portal's address and the
// channel unless that is restricted or someone's own, never its text. A failure goes to the log;
// nothing is tried again, and nothing logs the address.
func (s *Service) NotifyNewAsk(ctx context.Context, askID int64) {
	rows, err := s.DB.Pool.Query(ctx, askNotesSQL, askID)
	var notes []askNote
	if err == nil {
		notes, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (askNote, error) {
			var n askNote
			err := row.Scan(&n.person, &n.url, &n.channel, &n.author)
			return n, err
		})
	}
	if err != nil {
		s.Log.Warn("could not look up whom to notify of an ask", "ask_id", askID, "error", err.Error())
		return
	}
	if len(notes) == 0 {
		return
	}
	// The composition root logs it when the client could not be made.
	client := s.Egress
	if client == nil {
		return
	}
	portalURL := s.PublicURL + "/portal"
	// The posts outlive the request that wrote the ask.
	background := context.WithoutCancel(ctx)
	for _, note := range notes {
		go s.postNote(background, client, askID, note, portalURL)
	}
}

// postNote posts one note to its person's notify address, after checking the address against
// the rules again: they may have changed since it was set.
func (s *Service) postNote(ctx context.Context, client *http.Client, askID int64, note askNote, portalURL string) {
	to, err := egress.CheckURL(note.url, s.WebhooksLocal, egress.Notify)
	if err != nil {
		s.Log.Warn("a notify address no longer passes the address rules", "ask_id", askID, "person", note.person)
		return
	}
	body, err := noteBody(askID, note, portalURL)
	if err != nil {
		s.Log.Warn("could not post the note of an ask to the notify address", "ask_id", askID, "person", note.person)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, egress.PostTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to.String(), bytes.NewReader(body))
	if err != nil {
		s.Log.Warn("could not post the note of an ask to the notify address", "ask_id", askID, "person", note.person)
		return
	}
	// What reqwest sent: its default Accept, the client's User-Agent, and .json()'s type.
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "myllra/"+version.Version)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// The error names the address, so it stays out of the log.
		s.Log.Warn("could not post the note of an ask to the notify address", "ask_id", askID, "person", note.person)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		s.Log.Warn("a notify address refused the note of an ask", "ask_id", askID, "person", note.person, "status", resp.StatusCode)
	}
}

// noteBody is the JSON of one note, keys sorted as serde_json's json! writes them:
// {"ask_id", "channel", "event": "person_ask", "from", "person", "portal_url"}, without channel
// when the note leaves it out.
func noteBody(askID int64, note askNote, portalURL string) ([]byte, error) {
	body := map[string]any{
		"event":      "person_ask",
		"ask_id":     askID,
		"from":       note.author,
		"person":     note.person,
		"portal_url": portalURL,
	}
	if note.channel != nil {
		body["channel"] = *note.channel
	}
	return jsonx.MarshalSorted(body)
}

// ---- the host of a notify address ----

// MaskedURL is the host of a notify address, which is all the portal shows of it: the rest may
// hold a token. "(set)" when it has none. The host is written as the url crate wrote it, by the
// WHATWG URL standard: a domain in lower case with each label that is not ASCII in punycode, an
// IPv4 address (also in its short, hex and octal forms) in dotted decimal, and an IPv6 address
// compressed, in brackets.
func MaskedURL(raw string) string {
	host, ok := whatwgHostOf(raw)
	if !ok {
		return "(set)"
	}
	return host
}

// whatwgHostOf is the host of the URL raw as the WHATWG standard reads it; false when raw is no
// URL or has no host.
func whatwgHostOf(raw string) (string, bool) {
	// The standard drops leading and trailing controls and spaces and every tab and newline.
	raw = strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	raw = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, raw)
	// In an http or https URL a backslash is a slash, any slashes after the scheme lead to the
	// host, and the host is percent-decoded before it is read.
	if scheme, rest, found := strings.Cut(raw, ":"); found {
		if s := strings.ToLower(scheme); s == "http" || s == "https" {
			rest = strings.TrimLeft(strings.ReplaceAll(rest, `\`, "/"), "/")
			end := strings.IndexAny(rest, "/?#")
			if end < 0 {
				end = len(rest)
			}
			at := strings.LastIndexByte(rest[:end], '@') + 1
			host, err := neturl.PathUnescape(rest[at:end])
			// A forbidden code point that percent-decoding brings in makes the host invalid.
			if err != nil || (host != rest[at:end] && strings.ContainsAny(host, "\x00\t\n\r #%/:<>?@[\\]^|")) {
				return "", false
			}
			raw = s + "://" + rest[:at] + host + rest[end:]
		}
	}
	u, err := neturl.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	return whatwgHost(u.Hostname())
}

// whatwgHost serializes a host as the WHATWG standard does; false when it is no valid host.
func whatwgHost(host string) (string, bool) {
	if host == "" {
		return "", false
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false
		}
		return "[" + whatwgIPv6(addr) + "]", true
	}
	labels := strings.Split(strings.ToLower(host), ".")
	for i, label := range labels {
		if !isASCII(label) {
			labels[i] = "xn--" + punycode(label)
		}
	}
	domain := strings.Join(labels, ".")
	if !endsInANumber(domain) {
		return domain, true
	}
	return whatwgIPv4(domain)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// endsInANumber is the standard's "ends in a number" check: the last label, past one trailing
// dot, is digits or a hex number, so the host must be read as an IPv4 address.
func endsInANumber(domain string) bool {
	parts := strings.Split(domain, ".")
	if parts[len(parts)-1] == "" {
		if len(parts) == 1 {
			return false
		}
		parts = parts[:len(parts)-1]
	}
	last := parts[len(parts)-1]
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, ok := ipv4Number(last)
	return ok
}

// ipv4Number reads one part of an IPv4 address: decimal, 0x hex or 0-led octal.
func ipv4Number(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	base := 10
	switch {
	case len(part) >= 2 && (part[:2] == "0x" || part[:2] == "0X"):
		part, base = part[2:], 16
	case len(part) >= 2 && part[0] == '0':
		part, base = part[1:], 8
	}
	if part == "" {
		return 0, true
	}
	n, err := strconv.ParseUint(part, base, 64)
	if err != nil {
		// Digits that fit no uint64 are still a number, too large for an address.
		if errors.Is(err, strconv.ErrRange) {
			return 1 << 40, true
		}
		return 0, false
	}
	return n, true
}

// whatwgIPv4 parses domain as the standard's IPv4 parser does and writes it in dotted decimal.
func whatwgIPv4(domain string) (string, bool) {
	parts := strings.Split(domain, ".")
	if parts[len(parts)-1] == "" && len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return "", false
	}
	numbers := make([]uint64, len(parts))
	for i, part := range parts {
		n, ok := ipv4Number(part)
		if !ok {
			return "", false
		}
		numbers[i] = n
	}
	for _, n := range numbers[:len(numbers)-1] {
		if n > 255 {
			return "", false
		}
	}
	last := numbers[len(numbers)-1]
	if last >= 1<<(8*(5-len(numbers))) {
		return "", false
	}
	ipv4 := last
	for i, n := range numbers[:len(numbers)-1] {
		ipv4 += n << (8 * (3 - i))
	}
	return fmt.Sprintf("%d.%d.%d.%d", byte(ipv4>>24), byte(ipv4>>16), byte(ipv4>>8), byte(ipv4)), true
}

// whatwgIPv6 writes an IPv6 address as the standard does: eight lower-case hex pieces, the
// first longest run of two or more zero pieces written as ::, and never a dotted IPv4 tail.
func whatwgIPv6(addr netip.Addr) string {
	raw := addr.As16()
	var pieces [8]uint16
	for i := range pieces {
		pieces[i] = uint16(raw[2*i])<<8 | uint16(raw[2*i+1])
	}
	compress, longest := -1, 1
	for i := 0; i < 8; {
		if pieces[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && pieces[j] == 0 {
			j++
		}
		if j-i > longest {
			compress, longest = i, j-i
		}
		i = j
	}
	var b strings.Builder
	for i := 0; i < 8; i++ {
		if i == compress {
			if i == 0 {
				b.WriteString("::")
			} else {
				b.WriteString(":")
			}
			i += longest - 1
			continue
		}
		b.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
		if i != 7 {
			b.WriteByte(':')
		}
	}
	return b.String()
}

// punycode encodes a label as RFC 3492 does, without the xn-- prefix.
func punycode(label string) string {
	const (
		base, tmin, tmax, skew, damp = 36, 1, 26, 38, 700
		initialBias, initialN        = 72, 128
	)
	adapt := func(delta, points int, first bool) int {
		if first {
			delta /= damp
		} else {
			delta /= 2
		}
		delta += delta / points
		k := 0
		for delta > ((base-tmin)*tmax)/2 {
			delta /= base - tmin
			k += base
		}
		return k + (base-tmin+1)*delta/(delta+skew)
	}
	digit := func(d int) byte {
		if d < 26 {
			return byte('a' + d)
		}
		return byte('0' + d - 26)
	}
	runes := []rune(label)
	var out []byte
	for _, r := range runes {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	basic := len(out)
	if basic > 0 {
		out = append(out, '-')
	}
	n, delta, bias := initialN, 0, initialBias
	for handled := basic; handled < len(runes); {
		next := int(^uint32(0) >> 1)
		for _, r := range runes {
			if int(r) >= n && int(r) < next {
				next = int(r)
			}
		}
		delta += (next - n) * (handled + 1)
		n = next
		for _, r := range runes {
			if int(r) < n {
				delta++
			}
			if int(r) != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := min(max(k-bias, tmin), tmax)
				if q < t {
					break
				}
				out = append(out, digit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			out = append(out, digit(q))
			bias = adapt(delta, handled+1, handled == basic)
			delta = 0
			handled++
		}
		delta++
		n++
	}
	return string(out)
}
