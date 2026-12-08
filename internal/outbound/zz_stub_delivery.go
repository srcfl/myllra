package outbound

import (
	"context"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
)

const (
	// Batch is the most messages one post carries.
	Batch = 50
	// FirstPause and MaxPause bound the back-off after a failure.
	FirstPause = 5 * time.Second
	MaxPause   = 15 * time.Minute
)

// Wakes reports whether a message wakes a webhook's agent (an ask it should answer).
func Wakes(m *api.Message) bool { panic("not ported: delivery") }

// PauseAfter is the back-off after failures posts in a row failed.
func PauseAfter(failures uint32) time.Duration { panic("not ported: delivery") }

// Worker posts to webhooks.
type Worker struct {
	svc    *core.Service
	client *http.Client
}

// NewWorker makes the worker; client is egress.NewClient(local).
func NewWorker(svc *core.Service, client *http.Client) *Worker { panic("not ported: delivery") }

// Run delivers until ctx ends. A post cut off at shutdown goes again later: the cursor moves
// only after a 2xx.
func (w *Worker) Run(ctx context.Context) { panic("not ported: delivery") }
