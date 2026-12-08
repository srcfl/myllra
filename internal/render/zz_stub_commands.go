package render

import (
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// Time shows a time as the command line does.
func Time(t time.Time) string { panic("not ported: commands") }

// CleanText keeps line breaks and tabs and drops other control and bidi characters, so text a
// server sends cannot move the terminal's cursor or hide what follows.
func CleanText(raw string) string { panic("not ported: commands") }

// CleanLine is CleanText on one line: line breaks become spaces.
func CleanLine(raw string) string { panic("not ported: commands") }

func AskState(claim *api.Claim) string                     { panic("not ported: commands") }
func AuditEntries(r *api.AuditResponse) string             { panic("not ported: commands") }
func AuditVerify(r *api.AuditVerifyResponse) string        { panic("not ported: commands") }
func PersonState(m *api.Message) (string, bool)            { panic("not ported: commands") }
func Head(m *api.Message) string                           { panic("not ported: commands") }
func Message(m *api.Message) string                        { panic("not ported: commands") }
func Messages(list []api.Message) string                   { panic("not ported: commands") }
func WaitHeader(count int, more bool) string               { panic("not ported: commands") }
func Route(r *api.RouteResponse) string                    { panic("not ported: commands") }
func RoutingFeedback(events []api.RoutingEventInfo) string { panic("not ported: commands") }
func Me(me *api.Me) string                                 { panic("not ported: commands") }
func AsAuthor(a *api.Author) string                        { panic("not ported: commands") }
func Skills(r *api.SkillsResponse) string                  { panic("not ported: commands") }
func Persons(list []api.PersonInfo) string                 { panic("not ported: commands") }
func PersonAgents(p *api.PersonAgents) string              { panic("not ported: commands") }
func Channels(list []api.ChannelInfo) string               { panic("not ported: commands") }
func Leases(list []api.Lease) string                       { panic("not ported: commands") }
func Hooks(list []api.HookInfo) string                     { panic("not ported: commands") }
func Webhooks(list []api.WebhookInfo) string               { panic("not ported: commands") }
func Keys(list []api.KeyInfo) string                       { panic("not ported: commands") }
func AdminSessions(r *api.AdminSessionsResponse) string    { panic("not ported: commands") }
