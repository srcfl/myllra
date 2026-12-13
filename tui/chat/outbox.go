package chat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/render"
)

const (
	// sendTries is how often a message goes out before the person must decide, and sendWait how
	// long each try may take.
	sendTries = 4
	sendWait  = 15 * time.Second
)

// Pending is a message the person wrote that the server has not confirmed. It shows at once, and
// goes out again under the same ClientID, so that it is stored once however often it is sent.
type Pending struct {
	ClientID string `json:"client_id"`
	// To is the conversation it was written in, and Typed what was written there.
	To    Target `json:"to"`
	Typed string `json:"typed"`
	// Channel, Text, ReplyTo and Ask are the post. Channel is empty while the message it answers has
	// yet to be found.
	Channel string    `json:"channel"`
	Text    string    `json:"text"`
	ReplyTo *int64    `json:"reply_to,omitempty"`
	Ask     bool      `json:"ask,omitempty"`
	At      time.Time `json:"at"`
	// Problem is why it was not sent; empty while it is on its way.
	Problem string `json:"problem,omitempty"`

	// Only a message newer than the start of the send can confirm it.
	after, confirmed int64
}

// ErrReadOnly is for a message written in All traffic that answers nothing.
var ErrReadOnly = errors.New("All traffic is for reading: pick a channel, an agent or a person, or answer a message")

var errNotYet = errors.New("not connected yet: the server has not said who you are")

// Send posts what the person typed in the conversation to. It shows there at once and goes out in the
// background. An error says what is wrong with the text, and nothing is sent.
//
// Myllra has no direct messages: one to an agent or a person is a post in the own channel that names
// them. The person's other agents do not wake for it, and the server passes a copy on to another
// person's own channel (SPEC.md, "Reaching a person").
func (c *Client) Send(to Target, typed string) error {
	w, err := parse(strings.TrimSpace(typed))
	if err != nil {
		return err
	}
	if w.replyTo != 0 {
		return c.reply(to, w.replyTo, w, typed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.me == nil {
		return errNotYet
	}
	p := &Pending{To: to, Typed: typed, Channel: to.Name, Text: w.text, Ask: w.ask}
	switch to.Kind {
	case All:
		return ErrReadOnly
	case Agent:
		p.Channel, p.Text = c.store.me.OwnChannel, naming(w.text, to.Name)
	case Person:
		p.Channel, p.Text = c.store.me.OwnChannel, naming(w.text, to.Name, c.store.namesOf(to.Name)...)
	}
	return c.post(p)
}

// Reply posts what the person typed as an answer to message id.
func (c *Client) Reply(to Target, id int64, typed string) error {
	w, err := parse(strings.TrimSpace(typed))
	if err != nil {
		return err
	}
	if w.replyTo != 0 {
		id = w.replyTo
	}
	return c.reply(to, id, w, typed)
}

func (c *Client) reply(to Target, id int64, w words, typed string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.me == nil {
		return errNotYet
	}
	p := &Pending{To: to, Typed: typed, Text: w.text, ReplyTo: &id, Ask: w.ask}
	if parent := c.store.byID[id]; parent != nil {
		p.answer(parent)
	}
	return c.post(p)
}

// answer makes p a post in the channel of the message it answers. The author of a relayed copy cannot
// see the own channel it lies in, so an answer there names them and is passed back.
func (p *Pending) answer(parent *api.Message) {
	p.Channel = parent.Channel
	if parent.RelayedFrom != nil && parent.Author.Kind == api.AuthorAgent {
		p.Text = naming(p.Text, parent.Author.Handle)
	}
}

func (c *Client) post(p *Pending) error {
	if len(p.Text) > api.MaxTextBytes {
		return fmt.Errorf("message too long (%d of %d bytes)", len(p.Text), api.MaxTextBytes)
	}
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails: crypto/rand panics rather than return short
	p.ClientID, p.At = hex.EncodeToString(id[:]), c.now()
	c.outbox = append(c.outbox, p)
	c.changed()
	wake(c.sendNow)
	return nil
}

// Retry sends again what was not sent in the conversation t.
func (c *Client) Retry(t Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.outbox {
		if p.Problem != "" && (t.Kind == All || p.To == t || t == Target{Channel, p.Channel}) {
			p.Problem = ""
			c.changed()
		}
	}
	wake(c.sendNow)
}

// TakeBack forgets the last message that was not sent in t, and gives it back for the person to
// change.
func (c *Client) TakeBack(t Target) (Pending, bool) {
	return c.takeBack(t, "")
}

// TakeBackID takes back exactly the failed post the person saw. A second
// failure may have arrived in another conversation in the meantime.
func (c *Client) TakeBackID(id string) (Pending, bool) {
	if id == "" {
		return Pending{}, false
	}
	return c.takeBack(Target{}, id)
}

func (c *Client) takeBack(t Target, id string) (Pending, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range slices.Backward(c.outbox) {
		if id != "" && p.ClientID != id {
			continue
		}
		if p.Problem != "" && (t.Kind == All || p.To == t || t == Target{Channel, p.Channel}) {
			c.outbox = slices.Delete(c.outbox, i, i+1)
			c.changed()
			return *p, true
		}
	}
	return Pending{}, false
}

// Drain waits until nothing is on its way any more, at most for d, while Run goes on. It tells how
// many messages were not sent.
func (c *Client) Drain(d time.Duration) (unsent int) {
	for end := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		st := c.State()
		if st.Sending == 0 || time.Now().After(end) {
			return st.Sending + st.Failed
		}
	}
}

// sendAll posts what is in the outbox, one after the other, so that messages arrive in the order
// they were written.
func (c *Client) sendAll(ctx context.Context) {
	for {
		c.mu.Lock()
		var next *Pending
		if i := slices.IndexFunc(c.outbox, func(p *Pending) bool { return p.Problem == "" }); i >= 0 {
			next = c.outbox[i]
			next.after = c.store.top
			c.posting = next
		}
		c.mu.Unlock()
		if next == nil {
			select {
			case <-ctx.Done():
				return
			case <-c.sendNow:
			}
			continue
		}
		resp, err := c.deliver(ctx, next)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.posting = nil
		if err != nil && next.confirmed == 0 {
			next.Problem = err.Error()
			c.changed()
		} else {
			c.outbox = slices.DeleteFunc(c.outbox, func(p *Pending) bool { return p == next })
			if err == nil {
				// A post the partner gate holds is no message yet.
				if resp.Message.ID != 0 {
					c.store.add([]api.Message{resp.Message})
				}
				if text, bad := outcome(&resp); text != "" {
					c.note(bad, text)
				}
			}
			c.changed()
		}
		c.mu.Unlock()
	}
}

// deliver posts p, and again after a pause when no answer came.
func (c *Client) deliver(ctx context.Context, p *Pending) (resp api.PostResponse, err error) {
	for try := range sendTries {
		if try > 0 && !rest(ctx, c.timing.SendPause<<(try-1), nil) {
			return resp, ctx.Err()
		}
		if resp, err = c.deliverOnce(ctx, p); err == nil || !isTransient(err) {
			return resp, err
		}
	}
	return resp, err
}

func (c *Client) deliverOnce(ctx context.Context, p *Pending) (api.PostResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendWait)
	defer cancel()
	c.mu.Lock()
	post, channel := api.PostRequest{Text: p.Text, ReplyTo: p.ReplyTo, Ask: p.Ask, ClientID: &p.ClientID}, p.Channel
	c.mu.Unlock()
	if channel == "" {
		parent, err := c.srv.Message(ctx, *p.ReplyTo)
		if err != nil {
			return api.PostResponse{}, fmt.Errorf("message %d: %w", *p.ReplyTo, err)
		}
		c.mu.Lock()
		p.answer(&parent.Value.Message)
		post.Text, channel = p.Text, p.Channel
		c.mu.Unlock()
	}
	got, err := c.srv.Post(ctx, channel, &post)
	return got.Value, err
}

// A page can overtake a POST just like a feed event, especially on an older
// server. Only call this for pages that are about to enter the store.
func (c *Client) confirmPage(page []api.Message) {
	if c.posting != nil {
		for i := range page {
			c.confirm(&page[i])
		}
	}
}

// Neither feed nor history includes client_id. Match only the in-flight
// POST, never an identical message queued behind it or one from history.
func (c *Client) confirm(m *api.Message) {
	p := c.posting
	if p == nil || p.confirmed != 0 || m.ID <= p.after || c.store.byID[m.ID] != nil || !c.store.wroteHere(m) {
		return
	}
	if p.Channel == m.Channel && p.Ask == m.Ask && sameID(p.ReplyTo, m.ReplyTo) &&
		strings.TrimSpace(p.Text) == strings.TrimSpace(m.Text) {
		p.confirmed = m.ID
	}
}

func sameID(a, b *int64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// outcome says what became of a post when there is more to tell than that it is there.
func outcome(r *api.PostResponse) (text string, bad bool) {
	var parts []string
	if r.Gate != nil && r.Gate.Status != api.GateReleased {
		parts = append(parts, fmt.Sprintf("the partner gate has it: %s", r.Gate.Status))
	}
	for _, relayed := range r.Relayed {
		parts = append(parts, "passed on to "+render.AtNames(relayed.Agents, " "))
	}
	for _, u := range r.Unreachable {
		parts, bad = append(parts, "did not reach @"+u.Handle+": "+u.Detail), true
	}
	if len(r.UnknownMentions) > 0 {
		parts, bad = append(parts, "no one is called "+render.AtNames(r.UnknownMentions, " or ")), true
	}
	if r.Warning != nil {
		parts = append(parts, *r.Warning)
	}
	return strings.Join(parts, "; "), bad
}

var _ Server = (*client.Client)(nil)
