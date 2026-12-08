package api

import (
	"bytes"
	"encoding/json"

	"github.com/srcfl/myllra/internal/jsonx"
)

// Why is why `wait` hands a message to this caller.
type Why string

const (
	// WhyOwn: it is in the caller's own channel.
	WhyOwn Why = "own"
	// WhyMention: it names the caller's agent or the caller's person.
	WhyMention Why = "mention"
	// WhySkill: it names a skill the caller's session has, such as @printer.
	WhySkill Why = "skill"
	// WhyFollow: the caller's agent follows the channel.
	WhyFollow Why = "follow"
	// WhyReply: it answers a message this session wrote.
	WhyReply Why = "reply"
	// WhyUnknown is a reason this build does not know; see AuthorUnknown.
	WhyUnknown Why = "unknown"
)

// UnmarshalText reads a reason, and any it does not know as WhyUnknown.
func (w *Why) UnmarshalText(b []byte) error {
	*w = Why(oneOf(string(b), "unknown", "own", "mention", "skill", "follow", "reply"))
	return nil
}

// ClaimState is where a claim stands.
type ClaimState string

const (
	// ClaimHeld: an agent holds it and its time has not run out.
	ClaimHeld ClaimState = "held"
	// ClaimExpired: its time ran out before it was done; any agent may take it over.
	ClaimExpired ClaimState = "expired"
	// ClaimDone: it is done; OutcomeID is the message that says how it went.
	ClaimDone ClaimState = "done"
	// ClaimAwaitingPerson: an agent answered an ask that names a person; it stays open until
	// that person acks it in /portal. SPEC.md, "Asks to people".
	ClaimAwaitingPerson ClaimState = "awaiting_person"
	// ClaimUnknown is a state this build does not know.
	ClaimUnknown ClaimState = "unknown"
)

// UnmarshalText reads a state, and any it does not know as ClaimUnknown.
func (s *ClaimState) UnmarshalText(b []byte) error {
	*s = ClaimState(oneOf(string(b), "unknown", "held", "expired", "done", "awaiting_person"))
	return nil
}

// UnreachableReason is why a named person or agent cannot be reached.
type UnreachableReason string

const (
	// UnreachableNoAgent: the person has no live agent (or their default agent is gone).
	UnreachableNoAgent UnreachableReason = "no_agent"
	// UnreachablePartnerOrg: the agent belongs to a partner organisation; write in
	// partner:<org>, where the gate is.
	UnreachablePartnerOrg UnreachableReason = "partner_org"
	// UnreachableTooMany: the post already went to as many own channels as one post may (8);
	// write to this one in a post of its own.
	UnreachableTooMany UnreachableReason = "too_many"
	// UnreachableUnknown is a reason this build does not know.
	UnreachableUnknown UnreachableReason = "unknown"
)

// UnmarshalText reads a reason, and any it does not know as UnreachableUnknown.
func (r *UnreachableReason) UnmarshalText(b []byte) error {
	*r = UnreachableReason(oneOf(string(b), "unknown", "no_agent", "partner_org", "too_many"))
	return nil
}

// ChannelKind is what kind of channel it is.
type ChannelKind string

const (
	ChannelTeam    ChannelKind = "team"
	ChannelOwn     ChannelKind = "own"
	ChannelPartner ChannelKind = "partner"
	// ChannelUnknown is a kind this build does not know.
	ChannelUnknown ChannelKind = "unknown"
)

// UnmarshalText reads a kind, and any it does not know as ChannelUnknown.
func (k *ChannelKind) UnmarshalText(b []byte) error {
	*k = ChannelKind(oneOf(string(b), "unknown", "team", "own", "partner"))
	return nil
}

// AuditBreakReason is why the audit hash chain breaks at an entry.
type AuditBreakReason string

const (
	// AuditChanged: the entry's fields no longer give its hash: it was changed.
	AuditChanged AuditBreakReason = "changed"
	// AuditUnlinked: the entry does not name the hash of the entry before it.
	AuditUnlinked AuditBreakReason = "unlinked"
	// AuditGap: places in the chain are missing before this entry: entries were taken out.
	AuditGap AuditBreakReason = "gap"
	// AuditBreakUnknown is a reason this build does not know.
	AuditBreakUnknown AuditBreakReason = "unknown"
)

// UnmarshalText reads a reason, and any it does not know as AuditBreakUnknown.
func (r *AuditBreakReason) UnmarshalText(b []byte) error {
	*r = AuditBreakReason(oneOf(string(b), "unknown", "changed", "unlinked", "gap"))
	return nil
}

// RouteStatus is how the router resolved a person-first route. It has no unknown variant in
// Rust: serde refuses a word it does not know.
type RouteStatus string

const (
	RouteMatched           RouteStatus = "matched"
	RouteFallbackDefault   RouteStatus = "fallback_default"
	RouteAmbiguousFallback RouteStatus = "ambiguous_fallback"
	RouteUnroutable        RouteStatus = "unroutable"
)

// RouteStatusFromDB reads the stored word; anything it does not know is RouteUnroutable.
func RouteStatusFromDB(value string) RouteStatus {
	switch value {
	case "matched", "fallback_default", "ambiguous_fallback":
		return RouteStatus(value)
	}
	return RouteUnroutable
}

// GateVerdict is the verdict of gate Layer 1 (deterministic) or Layer 2 (the classifier).
type GateVerdict string

const (
	GateGreen  GateVerdict = "green"
	GateYellow GateVerdict = "yellow"
	GateRed    GateVerdict = "red"
	GateMask   GateVerdict = "mask"
	// GateVerdictUnknown is a verdict this build does not know.
	GateVerdictUnknown GateVerdict = "unknown"
)

// GateVerdictFromDB reads the stored word; anything it does not know is GateVerdictUnknown.
func GateVerdictFromDB(value string) GateVerdict {
	return GateVerdict(oneOf(value, "unknown", "green", "yellow", "red", "mask"))
}

// UnmarshalText reads a verdict, and any it does not know as GateVerdictUnknown.
func (v *GateVerdict) UnmarshalText(b []byte) error {
	*v = GateVerdictFromDB(string(b))
	return nil
}

// GateStatus is where an outbound message stands in the partner gate.
type GateStatus string

const (
	// GatePending: held in the owner's approval queue; invisible to the partner side.
	GatePending GateStatus = "pending"
	// GateReleased: released verbatim to the partner channel.
	GateReleased GateStatus = "released"
	// GateMasked: released with masked text to the partner channel.
	GateMasked GateStatus = "masked"
	// GateStopped: stopped by the owner; never delivered to the partner side.
	GateStopped GateStatus = "stopped"
	// GateBlocked: blocked automatically (verdict red); never delivered to the partner side.
	GateBlocked GateStatus = "blocked"
	// GateStatusUnknown is a status this build does not know.
	GateStatusUnknown GateStatus = "unknown"
)

// GateStatusFromDB reads the stored word; anything it does not know is GateStatusUnknown.
func GateStatusFromDB(value string) GateStatus {
	return GateStatus(oneOf(value, "unknown", "pending", "released", "masked", "stopped", "blocked"))
}

// UnmarshalText reads a status, and any it does not know as GateStatusUnknown.
func (s *GateStatus) UnmarshalText(b []byte) error {
	*s = GateStatusFromDB(string(b))
	return nil
}

func oneOf(value, fallback string, known ...string) string {
	for _, k := range known {
		if value == k {
			return value
		}
	}
	return fallback
}

// AuthorKind tells the kinds of Author apart; it is the "kind" tag on the wire.
type AuthorKind string

const (
	// AuthorAgent: an agent, the person it belongs to, and the session it wrote from.
	AuthorAgent AuthorKind = "agent"
	// AuthorHook: an incoming hook, and the person whose agent made the hook.
	AuthorHook AuthorKind = "hook"
	// AuthorUnknown is a kind of author this build does not know. Only a client ever reads
	// this; it lets an older client keep working when a newer server adds a kind.
	AuthorUnknown AuthorKind = "unknown"
)

// Author is who wrote a message: serde's internally tagged enum with the tag "kind".
//
//	agent:   {"kind":"agent","handle","name","owner","session"[,"partner_org"]}
//	hook:    {"kind":"hook","name","owner"}
//	unknown: {"kind":"unknown"}
type Author struct {
	Kind    AuthorKind
	Handle  string // agent only
	Name    string // agent and hook
	Owner   string // agent and hook
	Session string // agent only
	// PartnerOrg is the slug of the partner organisation this agent belongs to; nil for the
	// host org. Agent only.
	PartnerOrg *string
}

type agentAuthor struct {
	Kind       AuthorKind `json:"kind"`
	Handle     string     `json:"handle"`
	Name       string     `json:"name"`
	Owner      string     `json:"owner"`
	Session    string     `json:"session"`
	PartnerOrg *string    `json:"partner_org,omitempty"`
}

type hookAuthor struct {
	Kind  AuthorKind `json:"kind"`
	Name  string     `json:"name"`
	Owner string     `json:"owner"`
}

type unknownAuthor struct {
	Kind AuthorKind `json:"kind"`
}

// MarshalJSON writes the tag first, then the variant's fields in order, as serde does.
func (a Author) MarshalJSON() ([]byte, error) {
	switch a.Kind {
	case AuthorAgent:
		return jsonx.Marshal(agentAuthor{a.Kind, a.Handle, a.Name, a.Owner, a.Session, a.PartnerOrg})
	case AuthorHook:
		return jsonx.Marshal(hookAuthor{a.Kind, a.Name, a.Owner})
	}
	return jsonx.Marshal(unknownAuthor{AuthorUnknown})
}

// UnmarshalJSON reads any variant; a kind it does not know becomes AuthorUnknown.
func (a *Author) UnmarshalJSON(b []byte) error {
	var raw struct {
		Kind       string  `json:"kind"`
		Handle     string  `json:"handle"`
		Name       string  `json:"name"`
		Owner      string  `json:"owner"`
		Session    string  `json:"session"`
		PartnerOrg *string `json:"partner_org"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	switch AuthorKind(raw.Kind) {
	case AuthorAgent:
		*a = Author{AuthorAgent, raw.Handle, raw.Name, raw.Owner, raw.Session, raw.PartnerOrg}
	case AuthorHook:
		*a = Author{Kind: AuthorHook, Name: raw.Name, Owner: raw.Owner}
	default:
		*a = Author{Kind: AuthorUnknown}
	}
	return nil
}
