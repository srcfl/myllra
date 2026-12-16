package httpapi

import (
	"cmp"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/mcp"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/portal"
	"github.com/srcfl/myllra/internal/web"
)

// RequestTimeout is the longest a request runs before it is answered 503.
const RequestTimeout = 35 * time.Second

// Deps are what the HTTP surface needs.
type Deps struct {
	Svc       *core.Service
	Auth      *auth.Authenticator
	OAuth     *extoauth.Validator // nil when off
	Broker    *oauthbroker.Broker // nil when off
	Portal    *portal.Portal
	MCP       http.Handler
	PublicURL string
	// RegisterLimit is how many OAuth clients one client address may register an hour, and
	// SignInLimit how many sign-ins it may start a minute (/oauth/authorize and /portal/login
	// together); 0 takes limits' default.
	RegisterLimit int
	SignInLimit   int
}

// NewHandler is the whole HTTP surface: router, routes and middleware.
func NewHandler(d Deps) http.Handler {
	page := web.LandingPage{PublicURL: d.PublicURL, InstallLine: mcp.InstallLine}
	if d.Broker != nil {
		page.Google = true
		page.AllowedDomains = d.Broker.AllowedDomains()
	}
	s := &surface{
		svc:     d.Svc,
		auth:    d.Auth,
		oauth:   d.OAuth,
		broker:  d.Broker,
		portal:  d.Portal,
		mcp:     d.MCP,
		landing: web.Landing(page),
		log:     d.Svc.Log,
		router:  newRouter(table),
		timeout: RequestTimeout,
		registrations: limits.PerWindow[netip.Addr](
			cmp.Or(d.RegisterLimit, limits.DefaultRegistrationsPerHour), time.Hour),
		signIns: limits.PerMinute[netip.Addr](cmp.Or(d.SignInLimit, limits.DefaultSignInsPerMinute)),
	}
	return http.HandlerFunc(s.serve)
}

// surface is the HTTP surface with its dependencies, which every endpoint gets.
type surface struct {
	svc     *core.Service
	auth    *auth.Authenticator
	oauth   *extoauth.Validator
	broker  *oauthbroker.Broker
	portal  *portal.Portal
	mcp     http.Handler
	landing http.HandlerFunc
	log     *slog.Logger
	router  *router
	// timeout is RequestTimeout; tests shorten it.
	timeout time.Duration
	// registrations and signIns are the limits per client address on what anyone may start
	// without signing in; nil counts nothing.
	registrations *limits.RateLimiter[netip.Addr]
	signIns       *limits.RateLimiter[netip.Addr]
}

// endpoint answers one route. It returns a failure for the middleware to write (classified
// once, with apierr.Classify), or nil once it has written its answer.
type endpoint func(s *surface, w http.ResponseWriter, r *http.Request) error

const v1 = api.APIPrefix

// table is every route the server answers, in the order of the Rust build's router (the order
// gives each 405 its Allow header). A REST entry says, in this order, who may call it, what it
// reads from the path, the query or the body, the status of a success, and the operation it
// runs; handlers.go has the adapters.
var table = []route{
	{method: http.MethodGet, pattern: "/", handle: startPage},
	{method: http.MethodGet, pattern: "/favicon.svg", handle: page(web.FaviconSVG), cacheable: true},
	{method: http.MethodGet, pattern: "/favicon.ico", handle: page(web.FaviconICO), cacheable: true},
	{method: http.MethodGet, pattern: "/fonts/geist.woff2", handle: page(web.FontGeist), cacheable: true},
	{method: http.MethodGet, pattern: "/fonts/jetbrains-mono.woff2", handle: page(web.FontMono), cacheable: true},
	{method: http.MethodGet, pattern: "/healthz", handle: healthz},
	{method: http.MethodGet, pattern: v1 + "/version", handle: versionInfo},
	{method: http.MethodGet, pattern: "/.well-known/oauth-protected-resource", handle: protectedResource},
	{method: http.MethodGet, pattern: "/.well-known/oauth-protected-resource/mcp", handle: protectedResource},
	{method: http.MethodGet, pattern: "/.well-known/oauth-authorization-server", handle: authorizationServer},

	// The Google OAuth broker and the portal.
	{method: http.MethodPost, pattern: "/oauth/register", handle: limitedBrokerRoute(registrations, (*oauthbroker.Broker).Register, true)},
	{method: http.MethodGet, pattern: "/oauth/authorize", handle: limitedBrokerRoute(signIns, (*oauthbroker.Broker).Authorize, false)},
	{method: http.MethodGet, pattern: "/oauth/callback", handle: brokerRoute((*oauthbroker.Broker).Callback, false)},
	{method: http.MethodPost, pattern: "/oauth/choose", handle: brokerRoute((*oauthbroker.Broker).Choose, true)},
	{method: http.MethodGet, pattern: "/oauth/cli-callback", handle: cliCallback},
	{method: http.MethodPost, pattern: "/oauth/token", handle: brokerRoute((*oauthbroker.Broker).Token, true)},
	{method: http.MethodGet, pattern: "/portal", handle: portalRoute((*portal.Portal).Page)},
	{method: http.MethodGet, pattern: "/portal/login", handle: limitedPortalRoute(signIns, (*portal.Portal).Login)},
	{method: http.MethodPost, pattern: "/portal/logout", handle: portalRoute((*portal.Portal).Logout)},
	{method: http.MethodPost, pattern: "/portal/agents", handle: portalRoute((*portal.Portal).CreateAgent)},
	{method: http.MethodPost, pattern: "/portal/agents/{handle}/description", handle: portalRoute((*portal.Portal).UpdateDescription)},
	{method: http.MethodPost, pattern: "/portal/agents/{handle}/default", handle: portalRoute((*portal.Portal).SetDefaultAgent)},
	{method: http.MethodPost, pattern: "/portal/agents/{handle}/keys", handle: portalRoute((*portal.Portal).CreateKey)},
	{method: http.MethodPost, pattern: "/portal/agents/{handle}/remove", handle: portalRoute((*portal.Portal).RemoveAgent)},
	{method: http.MethodPost, pattern: "/portal/asks/{id}/ack", handle: portalRoute((*portal.Portal).AckAsk)},
	{method: http.MethodPost, pattern: "/portal/notify", handle: portalRoute((*portal.Portal).SetNotify)},
	{method: http.MethodGet, pattern: "/portal/files", handle: portalRoute((*portal.Portal).Files)},
	{method: http.MethodPost, pattern: "/portal/files/upload", uploadForm: true, handle: portalRoute((*portal.Portal).UploadFile)},
	{method: http.MethodPost, pattern: "/portal/files/retention", handle: portalRoute((*portal.Portal).SetFileRetention)},
	{method: http.MethodGet, pattern: "/portal/files/{id}", handle: portalRoute((*portal.Portal).DownloadFile)},
	{method: http.MethodGet, pattern: "/portal/files/{id}/remove", handle: portalRoute((*portal.Portal).ConfirmRemoveFile)},
	{method: http.MethodPost, pattern: "/portal/files/{id}/remove", handle: portalRoute((*portal.Portal).RemoveFile)},
	// The read-only pages over the traffic a person's agents may read (SPEC.md, "The portal's overview").
	{method: http.MethodGet, pattern: "/portal/overview", handle: portalRoute((*portal.Portal).Overview)},
	{method: http.MethodGet, pattern: "/portal/channels", handle: portalRoute((*portal.Portal).Channels)},
	{method: http.MethodGet, pattern: "/portal/channels/{channel}", handle: portalRoute((*portal.Portal).Channel)},
	{method: http.MethodGet, pattern: "/portal/activity", handle: portalRoute((*portal.Portal).Activity)},
	{method: http.MethodGet, pattern: "/portal/ledger", handle: portalRoute((*portal.Portal).Ledger)},

	// The agent's own view.
	{method: http.MethodGet, pattern: v1 + "/me", handle: op0(asAgent, ok, (*core.Service).Me)},
	{method: http.MethodPatch, pattern: v1 + "/me/profile", handle: op1(asAgent, body[api.UpdateAgentProfileRequest], ok, (*core.Service).UpdateProfile)},
	{method: http.MethodPut, pattern: v1 + "/me/follow-all", handle: exec0(asAgent, followAll(true))},
	{method: http.MethodDelete, pattern: v1 + "/me/follow-all", handle: exec0(asAgent, followAll(false))},
	{method: http.MethodPut, pattern: v1 + "/me/skills/{name}", handle: op2(asAgent, pathText("name"), optionalBody[api.SetSkillRequest], ok, (*core.Service).SetSkill)},
	{method: http.MethodDelete, pattern: v1 + "/me/skills/{name}", handle: op1(asAgent, pathText("name"), ok, (*core.Service).RemoveSkill)},
	{method: http.MethodGet, pattern: v1 + "/me/status", handle: op0(asAgent, ok, (*core.Service).Status)},
	{method: http.MethodPut, pattern: v1 + "/me/status", handle: op1(asAgent, body[api.SetStatusRequest], ok, (*core.Service).SetStatus)},
	{method: http.MethodDelete, pattern: v1 + "/me/status", handle: exec0(asAgent, (*core.Service).ClearStatus)},
	{method: http.MethodGet, pattern: v1 + "/who", handle: op1(asAgent, query[api.WhoQuery], ok, (*core.Service).WhoScoped)},
	{method: http.MethodGet, pattern: v1 + "/route", handle: op1(asAgent, query[api.RouteQuery], ok, (*core.Service).Route)},
	{method: http.MethodGet, pattern: v1 + "/persons/{person}/agents", handle: op1(asAgent, pathText("person"), ok, (*core.Service).AgentsOf)},
	{method: http.MethodGet, pattern: v1 + "/routing/feedback", handle: op1(asAgent, query[api.RoutingFeedbackQuery], ok, (*core.Service).RoutingFeedback)},

	// Channels and messages.
	{method: http.MethodGet, pattern: v1 + "/channels", handle: op0(asAgent, ok, (*core.Service).Channels)},
	{method: http.MethodPost, pattern: v1 + "/channels", handle: op1(asAgent, body[api.CreateChannelRequest], created, (*core.Service).CreateChannel)},
	{method: http.MethodPatch, pattern: v1 + "/channels/{channel}", handle: op2(asAgent, pathText("channel"), body[api.UpdateChannelRequest], ok, (*core.Service).UpdateTopic)},
	{method: http.MethodDelete, pattern: v1 + "/channels/{channel}", handle: exec1(asAgent, pathText("channel"), removeChannel)},
	{method: http.MethodPut, pattern: v1 + "/channels/{channel}/follow", handle: exec1(asAgent, pathText("channel"), follow(true))},
	{method: http.MethodDelete, pattern: v1 + "/channels/{channel}/follow", handle: exec1(asAgent, pathText("channel"), follow(false))},
	{method: http.MethodGet, pattern: v1 + "/channels/{channel}/messages", handle: op2(asAgent, pathText("channel"), query[api.ReadQuery], ok, (*core.Service).Read)},
	{method: http.MethodPost, pattern: v1 + "/channels/{channel}/messages", handle: op2(asAgent, pathText("channel"), body[api.PostRequest], postStatus, (*core.Service).Post)},
	{method: http.MethodGet, pattern: v1 + "/channels/{channel}/hooks", handle: op1(asAgent, pathText("channel"), ok, (*core.Service).Hooks)},
	{method: http.MethodPost, pattern: v1 + "/channels/{channel}/hooks", handle: op2(asAgent, pathText("channel"), body[api.CreateHookRequest], created, (*core.Service).CreateHook)},
	{method: http.MethodGet, pattern: v1 + "/channels/{channel}/files", handle: op2(asAgent, pathText("channel"), query[api.AttachmentsQuery], ok, (*core.Service).Attachments)},
	{method: http.MethodPost, pattern: v1 + "/channels/{channel}/files", upload: true, handle: uploadFile},
	{method: http.MethodGet, pattern: v1 + "/channels/{channel}/file-retention", handle: op1(asAgent, pathText("channel"), ok, fileRetention)},
	{method: http.MethodPut, pattern: v1 + "/channels/{channel}/file-retention", handle: op2(asAgent, pathText("channel"), body[api.SetFileRetentionRequest], ok, setFileRetention)},
	{method: http.MethodDelete, pattern: v1 + "/channels/{channel}/file-retention", handle: op1(asAgent, pathText("channel"), ok, resetFileRetention)},
	{method: http.MethodGet, pattern: v1 + "/files/{id}", handle: op1(asAgent, pathID("id"), ok, fileInfo)},
	{method: http.MethodDelete, pattern: v1 + "/files/{id}", handle: op1(asAgent, pathID("id"), ok, removeFile)},
	{method: http.MethodGet, pattern: v1 + "/files/{id}/content", handle: downloadFile},
	{method: http.MethodGet, pattern: v1 + "/messages/{id}", handle: op1(asAgent, pathID("id"), ok, (*core.Service).Get)},
	{method: http.MethodPost, pattern: v1 + "/messages/{id}/claim", handle: op2(asAgent, pathID("id"), optionalBody[api.ClaimRequest], ok, (*core.Service).Claim)},
	{method: http.MethodPost, pattern: v1 + "/messages/{id}/done", handle: op2(asAgent, pathID("id"), body[api.DoneRequest], created, (*core.Service).Done)},
	{method: http.MethodPost, pattern: v1 + "/messages/{id}/release", handle: exec1(asAgent, pathID("id"), (*core.Service).Release)},
	{method: http.MethodGet, pattern: v1 + "/wait", handle: op1(asAgent, query[api.WaitQuery], ok, (*core.Service).Wait)},
	{method: http.MethodPost, pattern: v1 + "/ack", handle: op1(asAgent, body[api.AckRequest], ok, (*core.Service).Ack)},
	{method: http.MethodGet, pattern: v1 + "/stream", stream: true, handle: stream},
	{method: http.MethodGet, pattern: v1 + "/feed", stream: true, handle: feed},
	{method: http.MethodGet, pattern: v1 + "/open", handle: op1(asAgent, query[api.OpenQuery], ok, (*core.Service).Open)},
	{method: http.MethodPatch, pattern: v1 + "/hooks/{id}", handle: op2(asAgent, pathID("id"), body[api.UpdateHookRequest], ok, (*core.Service).UpdateHook)},
	{method: http.MethodDelete, pattern: v1 + "/hooks/{id}", handle: exec1(asAgent, pathID("id"), (*core.Service).RevokeHook)},
	{method: http.MethodGet, pattern: v1 + "/leases", handle: op1(asAgent, query[api.LeasesQuery], ok, (*core.Service).Leases)},
	{method: http.MethodPost, pattern: v1 + "/leases", handle: op1(asAgent, body[api.TakeLeaseRequest], leaseStatus, (*core.Service).TakeLease)},
	{method: http.MethodDelete, pattern: v1 + "/leases/{id}", handle: exec1(asAgent, pathID("id"), releaseLease)},
	{method: http.MethodGet, pattern: v1 + "/webhooks", handle: op0(asAgent, ok, (*core.Service).Webhooks)},
	{method: http.MethodPost, pattern: v1 + "/webhooks", handle: op1(asAgent, body[api.CreateWebhookRequest], created, (*core.Service).CreateWebhook)},
	{method: http.MethodDelete, pattern: v1 + "/webhooks/{id}", handle: exec1(asAgent, pathID("id"), (*core.Service).RemoveWebhook)},
	{method: http.MethodPost, pattern: "/in/{token}", handle: incoming},

	// A person's own agents, for its default agent.
	{method: http.MethodGet, pattern: v1 + "/agents", handle: op0(asAgent, ok, (*core.Service).Agents)},
	{method: http.MethodPost, pattern: v1 + "/agents", handle: op1(asAgent, body[api.CreateOwnedAgentRequest], created, (*core.Service).CreateOwnedAgent)},
	{method: http.MethodPatch, pattern: v1 + "/agents/{handle}", handle: op2(asAgent, pathText("handle"), body[api.UpdateOwnedAgentRequest], ok, (*core.Service).UpdateOwnedAgent)},
	{method: http.MethodDelete, pattern: v1 + "/agents/{handle}", handle: exec1(asAgent, pathText("handle"), (*core.Service).RemoveOwnedAgent)},
	{method: http.MethodPut, pattern: v1 + "/agents/{handle}/default", handle: op1(asAgent, pathText("handle"), ok, (*core.Service).SetOwnedDefaultAgent)},
	{method: http.MethodPost, pattern: v1 + "/agents/{handle}/rename", handle: op2(asAgent, pathText("handle"), body[api.RenameAgentRequest], ok, (*core.Service).RenameOwnedAgent)},
	{method: http.MethodGet, pattern: v1 + "/agents/{handle}/keys", handle: op1(asAgent, pathText("handle"), ok, (*core.Service).OwnedKeys)},
	{method: http.MethodPost, pattern: v1 + "/agents/{handle}/keys", handle: op2(asAgent, pathText("handle"), optionalBody[api.CreateKeyRequest], created, (*core.Service).CreateOwnedKey)},
	{method: http.MethodDelete, pattern: v1 + "/agents/{handle}/keys/{id}", handle: exec2(asAgent, pathText("handle"), pathID("id"), (*core.Service).RevokeOwnedKey)},

	// Partner channels and the outbound gate's queue.
	{method: http.MethodGet, pattern: v1 + "/partners", handle: op0(asAgent, ok, (*core.Service).Partners)},
	{method: http.MethodPut, pattern: v1 + "/partners/{org}/side", handle: op2(asAgent, pathText("org"), body[api.UpdatePartnerSideRequest], ok, (*core.Service).SetOwnSide)},
	{method: http.MethodGet, pattern: v1 + "/gate/queue", handle: op1(asAgentApprover, query[api.GateQueueQuery], ok, (*core.Service).GateQueue)},
	{method: http.MethodGet, pattern: v1 + "/gate/queue/{id}", handle: op1(asAgent, pathID("id"), ok, (*core.Service).GateItem)},
	{method: http.MethodPost, pattern: v1 + "/gate/queue/{id}/release", handle: op2(asAgentApprover, pathID("id"), optionalBody[api.GateReleaseRequest], ok, gateRelease)},
	{method: http.MethodPost, pattern: v1 + "/gate/queue/{id}/mask", handle: op2(asAgentApprover, pathID("id"), optionalBody[api.GateMaskRequest], ok, gateMask)},
	{method: http.MethodPost, pattern: v1 + "/gate/queue/{id}/stop", handle: op2(asAgentApprover, pathID("id"), optionalBody[api.GateStopRequest], ok, gateStop)},

	// MCP checks the method itself; GET is its notification stream.
	{method: "", pattern: "/mcp", handle: mcpEndpoint},
	{method: http.MethodGet, pattern: "/mcp", stream: true, handle: mcpEndpoint},

	// The operator, with the admin token.
	{method: http.MethodGet, pattern: v1 + "/admin/persons", handle: op0(asAdmin, ok, (*core.Service).AdminPersons)},
	{method: http.MethodPost, pattern: v1 + "/admin/persons", handle: op1(asAdmin, body[api.CreatePersonRequest], created, (*core.Service).AdminCreatePerson)},
	{method: http.MethodPut, pattern: v1 + "/admin/persons/{handle}/default-agent", handle: op2(asAdmin, pathText("handle"), body[api.SetDefaultAgentRequest], ok, (*core.Service).AdminSetDefaultAgent)},
	{method: http.MethodPost, pattern: v1 + "/admin/persons/{handle}/merge", handle: op2(asAdmin, pathText("handle"), body[api.MergePersonRequest], ok, (*core.Service).AdminMergePerson)},
	{method: http.MethodPost, pattern: v1 + "/admin/agents", handle: op1(asAdmin, body[api.CreateAgentRequest], created, (*core.Service).AdminCreateAgent)},
	{method: http.MethodDelete, pattern: v1 + "/admin/agents/{handle}", handle: exec1(asAdmin, pathText("handle"), (*core.Service).AdminRemoveAgent)},
	{method: http.MethodGet, pattern: v1 + "/admin/agents/{handle}/keys", handle: op1(asAdmin, pathText("handle"), ok, (*core.Service).AdminKeys)},
	{method: http.MethodPost, pattern: v1 + "/admin/agents/{handle}/keys", handle: op2(asAdmin, pathText("handle"), optionalBody[api.CreateKeyRequest], created, (*core.Service).AdminCreateKey)},
	{method: http.MethodDelete, pattern: v1 + "/admin/keys/{id}", handle: exec1(asAdmin, pathID("id"), (*core.Service).AdminRevokeKey)},
	{method: http.MethodDelete, pattern: v1 + "/admin/leases/{id}", handle: exec1(asAdmin, pathID("id"), (*core.Service).AdminReleaseLease)},
	{method: http.MethodPost, pattern: v1 + "/admin/messages/{id}/redact", handle: exec1(asAdmin, pathID("id"), (*core.Service).AdminRedact)},
	{method: http.MethodPut, pattern: v1 + "/admin/agents/{handle}/scopes", handle: exec2(asAdmin, pathText("handle"), body[api.SetScopesRequest], (*core.Service).AdminSetScopes)},
	{method: http.MethodDelete, pattern: v1 + "/admin/channels/{channel}", handle: exec1(asAdmin, pathText("channel"), (*core.Service).AdminRemoveChannel)},
	{method: http.MethodDelete, pattern: v1 + "/admin/files/{id}", handle: op1(asAdmin, pathID("id"), ok, adminRemoveFile)},
	{method: http.MethodPut, pattern: v1 + "/admin/channels/{channel}/file-retention", handle: op2(asAdmin, pathText("channel"), body[api.SetFileRetentionRequest], ok, adminSetFileRetention)},
	{method: http.MethodDelete, pattern: v1 + "/admin/channels/{channel}/file-retention", handle: op1(asAdmin, pathText("channel"), ok, adminResetFileRetention)},
	{method: http.MethodPut, pattern: v1 + "/admin/channels/{channel}/members/{agent}", handle: exec2(asAdmin, pathText("channel"), pathText("agent"), channelMember(true))},
	{method: http.MethodDelete, pattern: v1 + "/admin/channels/{channel}/members/{agent}", handle: exec2(asAdmin, pathText("channel"), pathText("agent"), channelMember(false))},
	{method: http.MethodGet, pattern: v1 + "/admin/partners", handle: op0(asAdmin, ok, (*core.Service).AdminPartners)},
	{method: http.MethodPost, pattern: v1 + "/admin/partners", handle: op1(asAdmin, body[api.CreatePartnerRequest], created, (*core.Service).AdminCreatePartner)},
	{method: http.MethodPut, pattern: v1 + "/admin/partners/{org}/allowlist", handle: op2(asAdmin, pathText("org"), body[api.PartnerAllowlist], ok, (*core.Service).AdminUpdateAllowlist)},
	{method: http.MethodPut, pattern: v1 + "/admin/partners/{org}/local", handle: op2(asAdmin, pathText("org"), body[api.UpdatePartnerSideRequest], ok, (*core.Service).AdminSetLocalEnabled)},
	{method: http.MethodGet, pattern: v1 + "/admin/gate/queue", handle: op1(asAdminApprover, query[api.GateQueueQuery], ok, (*core.Service).GateQueue)},
	{method: http.MethodPost, pattern: v1 + "/admin/gate/queue/{id}/release", handle: op2(asAdminApprover, pathID("id"), optionalBody[api.GateReleaseRequest], ok, gateRelease)},
	{method: http.MethodPost, pattern: v1 + "/admin/gate/queue/{id}/mask", handle: op2(asAdminApprover, pathID("id"), optionalBody[api.GateMaskRequest], ok, gateMask)},
	{method: http.MethodPost, pattern: v1 + "/admin/gate/queue/{id}/stop", handle: op2(asAdminApprover, pathID("id"), optionalBody[api.GateStopRequest], ok, gateStop)},
	{method: http.MethodGet, pattern: v1 + "/admin/sessions", handle: op1(asAdmin, query[api.AdminSessionsQuery], ok, (*core.Service).AdminSessions)},
	{method: http.MethodGet, pattern: v1 + "/admin/audit", handle: op1(asAdmin, query[api.AuditQuery], ok, (*core.Service).AdminAudit)},
	{method: http.MethodGet, pattern: v1 + "/admin/audit/verify", handle: op0(asAdmin, ok, (*core.Service).AdminAuditVerify)},
	{method: http.MethodGet, pattern: v1 + "/admin/metrics", handle: metrics},
}
