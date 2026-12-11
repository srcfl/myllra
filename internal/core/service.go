package core

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/gate"
	"github.com/srcfl/myllra/internal/limits"
)

// Deps are what the operations need, passed in by the composition root (package server). There
// is no god object: the transports hold their own settings (admin token, trusted proxy, allowed
// origins, OAuth), and the Service holds only what operations use.
type Deps struct {
	DB  *db.DB
	Hub *db.Hub
	Log *slog.Logger
	// PublicURL is the address clients reach the server at, without a trailing slash. Hook
	// addresses start with it.
	PublicURL string
	// WebhooksLocal lets webhooks and notify addresses use http and reach private networks.
	WebhooksLocal bool
	// Cipher encrypts webhook secrets and authorization values at rest; nil leaves them plain.
	// It also seals the bytes of attachments, which are switched off without it.
	Cipher *crypto.SecretCipher
	// Blobs keeps the sealed bytes of attachments; nil means PostgresBlobs.
	Blobs BlobStore
	// AttachmentMaxBytes is the largest file the server takes, and ChannelAttachmentBytes what
	// one channel's files may take together; 0 means api.DefaultAttachmentMaxBytes and
	// api.DefaultChannelAttachmentBytes.
	AttachmentMaxBytes     int64
	ChannelAttachmentBytes int64
	// AttachmentRetentionDays is how many days a channel keeps a file unless it says otherwise;
	// 0 keeps files for good, and nil means api.DefaultAttachmentRetentionDays.
	AttachmentRetentionDays *uint32
	// Classifier is gate Layer 2; nil means gate.StubClassifier.
	Classifier gate.Classifier
	Metrics    *limits.Metrics
	Limits     *Limits
	// Egress posts notes to people's notify addresses; nil until one can be made.
	Egress *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Clients is what the server tells clients about their version and its address; nil means
	// a policy with its defaults (ClientPolicy).
	Clients *ClientPolicy
}

// Limits are the in-process limits the operations apply.
type Limits struct {
	AgentPosts     *limits.RateLimiter[int64]
	HookPosts      *limits.RateLimiter[int64]
	ChannelCreates *limits.RateLimiter[int64]
	HookCreates    *limits.RateLimiter[int64]
	LeaseTakes     *limits.RateLimiter[int64]
	// StatusSets counts the statuses each agent sets.
	StatusSets *limits.RateLimiter[int64]
	// AttachmentUploads counts the files each agent uploads.
	AttachmentUploads *limits.RateLimiter[int64]
	AgentManagement   *limits.RateLimiter[int64] // keyed by the person's id
	// ForbiddenAudit admits one audit entry a minute per person and change for a 403.
	ForbiddenAudit *limits.AuditSampler[PersonChange]
	// RateLimitedAudit admits one audit entry a minute per person for a 429.
	RateLimitedAudit *limits.AuditSampler[int64]
	Streams          *limits.StreamTracker
	AgentSeen        *limits.Throttle
	KeySeen          *limits.Throttle
	// ClientSeen spaces out client_sessions writes per session.
	ClientSeen *ClientSeen
}

// PersonChange keys the forbidden-change audit sampler.
type PersonChange struct {
	PersonID int64
	Change   limits.AgentChange
}

// DefaultLimits are the limits the Rust build uses.
func DefaultLimits() *Limits {
	return &Limits{
		AgentPosts:        limits.PerMinute[int64](limits.AgentPostsPerMinute),
		HookPosts:         limits.PerMinute[int64](limits.HookPostsPerMinute),
		ChannelCreates:    limits.PerMinute[int64](limits.ChannelCreatesPerMinute),
		HookCreates:       limits.PerMinute[int64](limits.HookCreatesPerMinute),
		LeaseTakes:        limits.PerMinute[int64](limits.LeaseTakesPerMinute),
		StatusSets:        limits.PerMinute[int64](limits.StatusSetsPerMinute),
		AttachmentUploads: limits.PerMinute[int64](limits.AttachmentUploadsPerMinute),
		AgentManagement:   limits.PerMinute[int64](limits.AgentManagementPerMinute),
		ForbiddenAudit:    limits.NewAuditSampler[PersonChange](limits.DenialAuditEvery),
		RateLimitedAudit:  limits.NewAuditSampler[int64](limits.DenialAuditEvery),
		Streams:           limits.NewStreamTracker(limits.MaxSSEStreamsPerAgent),
		AgentSeen:         limits.NewThrottle(limits.SeenEvery),
		KeySeen:           limits.NewThrottle(limits.SeenEvery),
		ClientSeen:        NewClientSeen(limits.SeenEvery),
	}
}

// Service runs the operations. Safe for concurrent use.
type Service struct {
	Deps
	// held are the cursors of the sessions whose waits and streams this process holds; a copy
	// of the Service shares them. nil keeps none, as in a Service made without New.
	held *heldCursors
}

// New makes a Service.
func New(d Deps) *Service {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Classifier == nil {
		d.Classifier = gate.StubClassifier{}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Metrics == nil {
		d.Metrics = &limits.Metrics{}
	}
	if d.Clients == nil {
		d.Clients = &ClientPolicy{}
	}
	return &Service{Deps: d, held: &heldCursors{}}
}

// HealthTimeout is how long /healthz waits for the database.
const HealthTimeout = 2 * time.Second

// Health is GET /healthz: nil when the database answers within 2 seconds.
func (s *Service) Health(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, HealthTimeout)
	defer cancel()
	if err := s.DB.Ping(ctx); err != nil {
		if ctx.Err() != nil {
			s.Log.Warn("health check: the database did not answer within 2 s")
		} else {
			s.Log.Warn("health check: the database failed", "error", err.Error())
		}
		return apierr.Unavailable("The database does not answer; try again later.")
	}
	return nil
}
