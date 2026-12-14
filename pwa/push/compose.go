package push

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/srcfl/myllra/internal/api"
)

const (
	// maxNotes is how many messages of one post get a note each; more become one summary.
	maxNotes = 3
	// maxBody is how much of a message's text a note shows, in characters.
	maxBody = 240
	// staleAfter is how old a message may be and still be worth waking a phone for. It is this old
	// when the push service was down, or the device was set up again after a while.
	staleAfter = 6 * time.Hour
)

// Note is one notification: what it says, where a tap leads, and the tag under which a later note
// with the same one takes its place.
type Note struct {
	Title, Body, Navigate, Tag string
	// Urgent asks the push service to wake a sleeping phone.
	Urgent bool
}

// payload is the note in the form of Declarative Web Push, which Safari shows by itself. The app's
// service worker reads the same form in every other browser.
func (n *Note) payload() ([]byte, error) {
	type notification struct {
		Title    string `json:"title"`
		Body     string `json:"body,omitempty"`
		Navigate string `json:"navigate"`
		Tag      string `json:"tag,omitempty"`
		Silent   bool   `json:"silent"`
	}
	return json.Marshal(struct {
		WebPush      int          `json:"web_push"`
		Notification notification `json:"notification"`
	}{8030, notification{n.Title, n.Body, n.Navigate, n.Tag, false}})
}

// Compose gives the notes for what Myllra posted for one device: none when its person asked for
// nothing of the kind. app is the app's own address.
func Compose(g *Grant, d *api.WebhookDelivery, app string, now time.Time) []Note {
	var wanted []*api.Message
	for i := range d.Messages {
		if m := &d.Messages[i]; wants(g, d, m, now) {
			wanted = append(wanted, m)
		}
	}
	if len(wanted) > maxNotes {
		return []Note{summary(wanted, app)}
	}
	notes := make([]Note, 0, len(wanted))
	for _, m := range wanted {
		notes = append(notes, note(g, m, app))
	}
	return notes
}

func wants(g *Grant, d *api.WebhookDelivery, m *api.Message, now time.Time) bool {
	switch {
	case m.Redacted, m.CreatedAt.Before(g.At), now.Sub(m.CreatedAt) > staleAfter:
		return false
	case m.UntrustedExternal && !g.Prefs.External:
		return false
	// What the person wrote on another device is no news to them.
	case m.Author.Kind == api.AuthorAgent && m.Author.Owner == g.Owner && FromPerson(m.Author.Session):
		return false
	}
	for _, why := range m.Why {
		switch why {
		case api.WhyMention:
			if g.Prefs.Mentions {
				return true
			}
		case api.WhyReply:
			if g.Prefs.Replies {
				return true
			}
		case api.WhyOwn:
			// A message that names someone has that reason too, and only it counts then.
			if m.Ask && g.Prefs.Asks || g.Prefs.Own && !slices.Contains(m.Why, api.WhyMention) {
				return true
			}
		case api.WhyFollow:
			if g.Prefs.Follow {
				return true
			}
		}
	}
	return false
}

// FromPerson reports whether a session's label says that a person writes in it, in this app or in
// myllra-tui.
func FromPerson(session string) bool {
	return session == "web" || session == "tui" || strings.HasSuffix(session, "/web") || strings.HasSuffix(session, "/tui")
}

// note words one message. All of it is text that others wrote, and it is shown as text.
func note(g *Grant, m *api.Message, app string) Note {
	who := "someone"
	switch m.Author.Kind {
	case api.AuthorAgent:
		who = m.Author.Handle
		if FromPerson(m.Author.Session) {
			who = m.Author.Owner
		}
	case api.AuthorHook:
		who = m.Author.Name
	}
	title := line(who, 60)
	if m.UntrustedExternal {
		title = "External: " + title
	}
	if m.Ask {
		title += " asks"
	}
	// A relayed copy lies in the person's own channel because it was written to them alone.
	if m.RelayedFrom == nil {
		where := "#" + line(m.Channel, 60)
		if strings.HasPrefix(m.Channel, "own-") {
			where = "your own channel"
		}
		title += " in " + where
	}
	body := "Open Myllra to read it."
	if !g.Prefs.HideText {
		body = line(Said(m), maxBody)
	}
	return Note{
		Title:    title,
		Body:     body,
		Navigate: app + "/c/" + url.PathEscape(m.Channel) + "/" + strconv.FormatInt(m.ID, 10),
		Tag:      "m" + strconv.FormatInt(m.ID, 10),
		Urgent:   m.Ask || slices.Contains(m.Why, api.WhyMention),
	}
}

// summary is one note for many messages: how many there are in which channel.
func summary(messages []*api.Message, app string) Note {
	count := map[string]int{}
	var order []string
	for _, m := range messages {
		if count[m.Channel] == 0 {
			order = append(order, m.Channel)
		}
		count[m.Channel]++
	}
	parts := make([]string, 0, len(order))
	for _, c := range order {
		parts = append(parts, fmt.Sprintf("#%s %d", line(c, 40), count[c]))
	}
	return Note{
		Title:    fmt.Sprintf("%d new messages", len(messages)),
		Body:     line(strings.Join(parts, " · "), maxBody),
		Navigate: app + "/all",
		Tag:      "summary",
		Urgent:   true,
	}
}

// Said is what a message says, without the note the server puts before a relayed copy.
func Said(m *api.Message) string {
	if m.RelayedFrom != nil {
		if before, after, ok := strings.Cut(m.Text, "] "); ok && strings.HasPrefix(before, "@") && strings.Contains(before, " [relayed from #") {
			return after
		}
	}
	return m.Text
}

// line is s on one line of at most n characters, without what shows nothing but may carry hidden
// text or turn the line around.
func line(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), r != 0x200d && unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if rs := []rune(s); len(rs) > n {
		return strings.TrimRight(string(rs[:n-1]), " ") + "…"
	}
	return s
}
