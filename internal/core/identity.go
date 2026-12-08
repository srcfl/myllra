package core

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/srcfl/myllra/internal/apierr"
)

// Caller is an agent that showed a live key or token, and the session it speaks from. Every
// operation an agent can run takes one. It holds no secret, so it is safe to log.
type Caller struct {
	AgentID      int64
	Handle       string
	Name         string
	Kind         string
	OwnerID      int64
	OwnerHandle  string
	OwnerName    string
	OwnChannelID int64
	// OwnChannel is the real name of the owner's own channel, own-<handle>.
	OwnChannel string
	// KeyID is 0 for an OAuth token.
	KeyID   int64
	Session string
	Scopes  []string
	// PartnerOrgID and PartnerOrg are nil for the host org; set when this agent's owner
	// belongs to a partner org.
	PartnerOrgID *int64
	PartnerOrg   *string
}

// RequireScope is 403 forbidden unless the caller holds scope.
func (c *Caller) RequireScope(scope string) error {
	if slices.Contains(c.Scopes, scope) {
		return nil
	}
	return apierr.Forbidden(fmt.Sprintf("This agent or token lacks the \"%s\" scope.", scope))
}

// Scopes.
var (
	// DefaultScopes are what a new host agent gets when no one names scopes.
	DefaultScopes = []string{"read", "write", "hooks", "channels"}
	// PartnerScopes are the minimal scopes a partner organisation's agent may hold.
	PartnerScopes = []string{"read", "write"}
	// KnownScopes are every scope an agent may hold. agents is never a default: a new agent gets
	// it only when its creator holds it and names it. The default agent may manage agents
	// without it.
	KnownScopes = []string{"read", "write", "hooks", "channels", "agents"}
)

// AgentsScope lets an agent that is not the default manage its person's agents.
const AgentsScope = "agents"

// ValidateScopes refuses a scope no agent may hold.
func ValidateScopes(scopes []string) error {
	for _, s := range scopes {
		if !slices.Contains(KnownScopes, s) {
			return apierr.Invalid(fmt.Sprintf("Unknown scope %s; allowed scopes are %s.", rustDebugString(s), strings.Join(KnownScopes, ", ")))
		}
	}
	return nil
}

// ValidatePartnerScopes refuses an empty list or a scope a partner agent may not hold.
func ValidatePartnerScopes(scopes []string) error {
	if len(scopes) == 0 {
		return apierr.Invalid("Partner agents must hold at least one minimal scope (read, write).")
	}
	for _, s := range scopes {
		if !slices.Contains(PartnerScopes, s) {
			return apierr.Invalid(fmt.Sprintf("Partner agents may only hold minimal scopes (read, write); %s is not allowed.", rustDebugString(s)))
		}
	}
	return nil
}

// Admin is the proof that a request showed the admin token, and what the request said about its
// client (its User-Agent), so the audit log can say where the call came from. It holds no part
// of the token and no address. Only package auth makes one (auth.Admin).
type Admin struct {
	client *string
}

// NewAdmin is for package auth, after it checked the token; client is from ClientFromHeaders.
func NewAdmin(client *string) Admin { return Admin{client: client} }

// Actor is who the audit log names for this operator.
func (a Admin) Actor() Actor { return AdminTokenActor(a.client) }

// Actor kinds, as audit_log.actor_type holds them (migration 0016).
const (
	ActorAdminToken = "admin_token"
	ActorAgent      = "agent"
	ActorPerson     = "person"
	ActorSystem     = "system"
	// ActorUnknown is what the API says for an entry written before actors were recorded.
	ActorUnknown = "unknown"
	// AdminTokenLabel is the fixed, non-secret label of the admin token in the log.
	AdminTokenLabel = "admin-token"
)

// Actor is who did one thing: what every audit_log entry names. It holds no secret. Make one
// with AdminTokenActor, AgentActor, PersonActor or SystemActor.
type Actor struct {
	kind string
	// agentID and rawSession find what an agent's session reported about its client when the
	// entry is written.
	agentID    *int64
	rawSession *string
	id         *string
	name       *string
	session    *string
	client     *string
}

// Kind is one of the Actor* kinds.
func (a Actor) Kind() string { return a.kind }

// ID is the actor's stable id: a handle, or admin-token.
func (a Actor) ID() *string { return a.id }

// rustDebugString formats s as Rust's {:?} does for a str: quoted, with \" \\ \n \r \t \0
// escaped, and \u{..} for any other character that is not printable (control, format, private
// use, unassigned, and separators other than the ASCII space) or that extends a grapheme (a
// combining mark).
func rustDebugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if !unicode.IsPrint(r) || unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
