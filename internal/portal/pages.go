package portal

import (
	"embed"
	"net/http"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/tokens"
)

//go:embed templates/*.html
var templateFiles embed.FS

var pages = oauthbroker.ParseTemplates(templateFiles, "templates/*.html")

func writePage(w http.ResponseWriter, name string, data any) error {
	body, err := oauthbroker.Render(pages, name, data)
	if err != nil {
		return err
	}
	oauthbroker.WriteHTML(w, http.StatusOK, oauthbroker.PageCSP, body)
	return nil
}

// writeLogin is the page for a browser without a session: a way to sign in with Google, or how
// to turn that on.
func (p *Portal) writeLogin(w http.ResponseWriter) error {
	view := struct {
		Enabled bool
		Note    string
	}{Enabled: p.broker.Enabled()}
	if domains := p.broker.AllowedDomains(); len(domains) > 0 {
		view.Note = "Sign in with your Google Workspace account (" + strings.Join(domains, ", ") +
			") to manage your Myllra agents and API keys."
	} else {
		view.Note = "Sign in with your Google account to manage your Myllra agents and API keys."
	}
	return writePage(w, "login.html", view)
}

// dashboardView is what dashboard.html shows.
type dashboardView struct {
	PersonHandle string
	PersonName   string
	// Email is "-" for a person without one.
	Email      string
	OwnChannel string
	CSRF       string
	Banner     *banner
	Asks       []askView
	// Notify is where notes about asks go, nil when nowhere.
	Notify *string
	Agents []agentView
}

// banner shows a key just made, the one time it can be seen, with what to paste where.
type banner struct {
	Label, Agent, Secret, CLI, MCP string
}

func newBanner(publicURL, label, agent string, key tokens.Secret) *banner {
	mcp, err := jsonx.MarshalPretty(map[string]any{
		"mcpServers": map[string]any{
			"myllra": map[string]any{
				"type":    "http",
				"url":     publicURL + "/mcp",
				"headers": map[string]any{"Authorization": "Bearer " + key.Value},
			},
		},
	})
	if err != nil {
		mcp = nil
	}
	return &banner{
		Label:  label,
		Agent:  agent,
		Secret: key.Value,
		CLI:    "myllra login --url " + publicURL + " --key " + key.Value,
		MCP:    string(mcp),
	}
}

type askView struct {
	core.AwaitingAsk
	Created string
}

type agentView struct {
	Handle string
	Name   string
	// Kind is "-" when the agent has none.
	Kind string
	// Scopes is the agent's scopes joined with ", ", "(none)" when it has none.
	Scopes      string
	LastSeen    string
	Description string
	IsDefault   bool
	Removed     bool
	Keys        []keyView
	// Doing is what the agent's sessions say they are doing now, the newest first.
	Doing []sessionDoing
}

// sessionDoing is one session's status on the dashboard.
type sessionDoing struct {
	Session, Text, For string
}

type keyView struct {
	Prefix, Label, State, Created, Used string
}

const (
	minuteUTC = "2006-01-02 15:04 UTC"
	minute    = "2006-01-02 15:04"
	day       = "2006-01-02"
)

// writeDashboard is the signed-in person's page; with b, it shows a key just made.
func (p *Portal) writeDashboard(r *http.Request, w http.ResponseWriter, s *oauthbroker.Session, b *banner) error {
	ctx := r.Context()
	q := p.svc.DB.Pool
	agents, err := agentsOf(ctx, q, s.PersonID)
	if err != nil {
		return err
	}
	ids := make([]int64, len(agents))
	for i, a := range agents {
		ids[i] = a.id
	}
	keys, err := keysOf(ctx, q, ids)
	if err != nil {
		return err
	}
	asks, err := p.svc.AwaitingAsks(ctx, s.PersonID)
	if err != nil {
		return err
	}
	notify, err := p.svc.NotifyHost(ctx, s.PersonID)
	if err != nil {
		return err
	}
	statuses, err := core.LiveStatuses(ctx, q, ids, false)
	if err != nil {
		return err
	}

	return writePage(w, "dashboard.html", dashboardOf(s, agents, keys, asks, notify, b, statuses, p.svc.Now()))
}

// dashboardOf is what the dashboard shows of what the database holds; keys run out at now, and
// statuses have stood until now.
func dashboardOf(s *oauthbroker.Session, agents []agentRow, keys []keyRow, asks []core.AwaitingAsk,
	notify *string, b *banner, statuses []core.AgentStatus, now time.Time,
) dashboardView {
	view := dashboardView{
		PersonHandle: s.PersonHandle,
		PersonName:   s.PersonName,
		Email:        "-",
		OwnChannel:   s.OwnChannel,
		CSRF:         s.CSRF,
		Banner:       b,
		Notify:       notify,
	}
	if s.PersonEmail != nil {
		view.Email = *s.PersonEmail
	}
	for _, a := range asks {
		view.Asks = append(view.Asks, askView{AwaitingAsk: a, Created: a.CreatedAt.UTC().Format(minuteUTC)})
	}
	for _, a := range agents {
		v := agentView{
			Handle:      a.handle,
			Name:        a.name,
			Kind:        a.kind,
			Scopes:      strings.Join(a.scopes, ", "),
			LastSeen:    "never",
			Description: a.description,
			IsDefault:   a.isDefault,
			Removed:     a.removedAt != nil,
		}
		if v.Kind == "" {
			v.Kind = "-"
		}
		if len(a.scopes) == 0 {
			v.Scopes = "(none)"
		}
		if a.lastSeenAt != nil {
			v.LastSeen = a.lastSeenAt.UTC().Format(minuteUTC)
		}
		for _, k := range keys {
			if k.agentID == a.id {
				v.Keys = append(v.Keys, keyViewOf(k, now))
			}
		}
		for _, st := range statuses {
			if st.AgentID == a.id {
				v.Doing = append(v.Doing, sessionDoing{Session: st.Session, Text: st.Text, For: standing(now.Sub(st.Since))})
			}
		}
		view.Agents = append(view.Agents, v)
	}
	return view
}

func keyViewOf(k keyRow, now time.Time) keyView {
	v := keyView{Prefix: k.prefix, Label: k.label, State: "active", Created: k.createdAt.UTC().Format(day), Used: "unused"}
	switch {
	case k.revokedAt != nil:
		v.State = "revoked"
	case k.expiresAt != nil && !k.expiresAt.After(now):
		v.State = "expired"
	}
	if k.lastUsedAt != nil {
		v.Used = k.lastUsedAt.UTC().Format(minute)
	}
	return v
}
