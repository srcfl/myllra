package outbound

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/jsonx"
)

const (
	// Batch is the most messages one post carries.
	Batch = 50
	// FirstPause is the pause after the first failure; it doubles after each one, up to
	// MaxPause.
	FirstPause = 5 * time.Second
	MaxPause   = 15 * time.Minute
	// recheckEvery is how often the worker looks for due webhooks without a wake-up: a pause
	// that ran out is noticed this soon.
	recheckEvery = FirstPause
	// maxConcurrent is how many webhooks one process posts to at a time.
	maxConcurrent = 16
)

// releaseTimeout bounds letting go of a lease: less than the second the server's workers have left
// once it has stopped. The tests give it longer, so that a busy machine does not fail them.
var releaseTimeout = 500 * time.Millisecond

// Wakes reports whether a delivered message wakes the agent for an answer: an open ask that
// names it, its person, a skill of its session, is in its own channel, or answers this session.
// An ask that comes only because the agent follows the channel is for someone, not necessarily
// for it.
func Wakes(m *api.Message) bool {
	if !m.Ask || m.Redacted || m.AckedBy != nil || m.Claim != nil {
		return false
	}
	for _, why := range m.Why {
		switch why {
		case api.WhyOwn, api.WhyMention, api.WhySkill, api.WhyReply:
			return true
		}
	}
	return false
}

// PauseAfter is how long to wait before the next try after failures failures in a row: 5 s
// after the first, doubling after each, at most 15 minutes. 0 counts as 1.
func PauseAfter(failures uint32) time.Duration {
	doublings := min(max(failures, 1)-1, 20)
	return min(FirstPause<<doublings, MaxPause)
}

// Worker posts each message wait would hand a webhook's session to the webhook's address, signed
// with its secret. SPEC.md, "Webhooks", gives the rules.
//
// One loop per process looks for webhooks with something to do: at start, each time a message
// lands (the wake-up wait uses), and every 5 seconds. Up to maxConcurrent webhooks run at
// once. A lease on the webhook's row keeps a second server process off it while one posts.
type Worker struct {
	svc    *core.Service
	client *http.Client
	// local: addresses may use http and name this machine (MYLLRA_WEBHOOKS_LOCAL).
	local bool
}

// NewWorker makes the worker; client is egress.NewClient(svc.WebhooksLocal).
func NewWorker(svc *core.Service, client *http.Client) *Worker {
	return &Worker{svc: svc, client: client, local: svc.WebhooksLocal}
}

// Run delivers until ctx ends or the server stops. A post cut off then goes again from the next
// server, so its messages may come twice: the cursor moves only after a 2xx.
func (w *Worker) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	var jobs sync.WaitGroup
	defer jobs.Wait()
	defer cancel()

	hub := w.svc.Hub
	var mu sync.Mutex
	busy := map[int64]bool{}
	permits := make(chan struct{}, maxConcurrent)
	// again is a look the loop owes: a message landed while a webhook's round ran, so the
	// webhook was busy when the wake-up came.
	again := make(chan struct{}, 1)
	for {
		// Subscribe before looking: a message that lands during the look still wakes us.
		sig, woke := hub.Subscribe()
		ids, err := w.svc.DueWebhooks(ctx)
		if err != nil && ctx.Err() == nil {
			w.svc.Log.Warn("could not list the webhooks", "error", err.Error())
		}
		for _, id := range ids {
			mu.Lock()
			fresh := !busy[id]
			busy[id] = true
			mu.Unlock()
			if !fresh {
				continue
			}
			// Keep excess work in the slice of IDs until a slot opens.
			select {
			case permits <- struct{}{}:
			case <-ctx.Done():
				return
			case <-hub.Stopping():
				return
			}
			jobs.Go(func() {
				err := w.round(ctx, id)
				// Free this webhook before signalling another look. Otherwise the
				// loop can consume the wake-up while the webhook still looks busy.
				mu.Lock()
				delete(busy, id)
				mu.Unlock()
				<-permits
				if err != nil && ctx.Err() == nil {
					w.svc.Log.Warn("a webhook round failed", "webhook", id, "error", err.Error())
				}
				// Look again only if a message landed while this round ran; otherwise an idle
				// webhook would spin.
				if hub.Current().Seq != sig.Seq {
					select {
					case again <- struct{}{}:
					default:
					}
				}
			})
		}
		select {
		case <-woke:
		case <-again:
		case <-time.After(recheckEvery):
		case <-ctx.Done():
			return
		case <-hub.Stopping():
			return
		}
	}
}

// round posts batch after batch until nothing waits, a post fails, or another process holds the
// webhook.
func (w *Worker) round(ctx context.Context, id int64) error {
	for {
		hook, err := w.svc.LeaseWebhook(ctx, id)
		if err != nil || hook == nil {
			return err
		}
		found, err := w.svc.WebhookLook(ctx, hook, Batch)
		if err != nil {
			w.release(ctx, hook)
			return err
		}
		if len(found.Messages) == 0 {
			err := w.svc.WebhookQuiet(ctx, hook, found.Top)
			if err != nil {
				w.release(ctx, hook)
			}
			return err
		}
		body := api.WebhookDelivery{
			WebhookID: id,
			Agent:     hook.Agent,
			Session:   hook.Session,
			Messages:  found.Messages,
			More:      found.More,
		}
		if why := w.post(ctx, hook, &body); why != "" {
			if ctx.Err() != nil {
				// Cut off as the server stops: no failure of the address's. The same messages go
				// again from the next server.
				w.release(ctx, hook)
				return ctx.Err()
			}
			failures := hook.Failures
			if failures < ^uint32(0) {
				failures++
			}
			return w.recorded(ctx, hook, w.svc.WebhookFailed(ctx, hook, why, PauseAfter(failures)))
		}
		var woke *int64
		for i := range found.Messages {
			if Wakes(&found.Messages[i]) {
				woke = &found.Messages[i].ID
				break
			}
		}
		if err := w.recorded(ctx, hook, w.svc.WebhookDelivered(ctx, hook, found.Messages[len(found.Messages)-1].ID, woke)); err != nil {
			return err
		}
		if !found.More {
			return nil
		}
	}
}

// recorded gives back err, what came of writing down a post's result. When the write failed as the
// server stops, it lets go of the lease. When it failed otherwise, the lease stays until it runs
// out: the post went out, and without a pause on record the same messages would go every few
// seconds for as long as the writes fail.
func (w *Worker) recorded(ctx context.Context, hook *core.LeasedWebhook, err error) error {
	if err != nil && ctx.Err() != nil {
		w.release(ctx, hook)
	}
	return err
}

// release lets go of the lease of a round that ends without a result, also when ctx has ended. If
// that fails, the lease runs out by itself.
func (w *Worker) release(ctx context.Context, hook *core.LeasedWebhook) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := w.svc.ReleaseWebhook(ctx, hook); err != nil {
		w.svc.Log.Warn("could not let go of a webhook", "webhook", hook.ID, "error", err.Error())
	}
}

// post makes one signed post. It gives "" for a 2xx, and otherwise the reason for last_error:
// never the address, the secret or what came back.
func (w *Worker) post(ctx context.Context, hook *core.LeasedWebhook, delivery *api.WebhookDelivery) string {
	// The rules may have changed since the webhook was made.
	addr, err := egress.CheckURL(hook.URL, w.local, egress.Webhook)
	if err != nil {
		return err.Error()
	}
	secret, err := w.svc.WebhookSecret(hook)
	if err != nil {
		return err.Error()
	}
	body, err := jsonx.Marshal(delivery)
	if err != nil {
		return "could not write the body"
	}
	authorization, err := w.svc.WebhookAuthorization(hook)
	if err != nil {
		return err.Error()
	}
	req, err := addr.NewRequest(ctx, http.MethodPost, bytes.NewReader(body))
	if err != nil {
		return "could not post"
	}
	sign(req.Header, delivery.WebhookID, secret, w.svc.Now().Unix(), body)
	if authorization != nil {
		req.Header.Set("Authorization", *authorization)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return egress.Reason(err)
	}
	// The answer's body is not read: as with the Rust build, only its status counts.
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		w.svc.Metrics.WebhookDeliveries.Add(1)
		return ""
	}
	w.svc.Metrics.WebhookFailures.Add(1)
	return fmt.Sprintf("HTTP %d", resp.StatusCode)
}

// sign sets the headers of a post: its type, the webhook's id, when it was signed, and the
// signatures, under the Myllra- names and the Myller- ones that receivers written before the
// rename check, and as GitHub's X-Hub-Signature-256.
func sign(h http.Header, webhookID int64, secret string, timestamp int64, body []byte) {
	id := strconv.FormatInt(webhookID, 10)
	at := strconv.FormatInt(timestamp, 10)
	signature := api.WebhookSignature(secret, timestamp, body)
	signature512 := api.WebhookSignature512(secret, timestamp, body)
	h.Set("Content-Type", "application/json")
	for _, names := range [][4]string{
		{api.WebhookIDHeader, api.WebhookTimestampHeader, api.WebhookSignatureHeader, api.WebhookSignature512Header},
		{api.LegacyWebhookIDHeader, api.LegacyWebhookTimestampHeader, api.LegacyWebhookSignatureHeader, api.LegacyWebhookSignature512Header},
	} {
		h.Set(names[0], id)
		h.Set(names[1], at)
		h.Set(names[2], signature)
		h.Set(names[3], signature512)
	}
	h.Set(api.WebhookHubSignatureHeader, api.WebhookHubSignature(secret, body))
}
