package push

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

const (
	// maxPost is the largest post Hook reads: 50 messages of 16 KiB, and room for what JSON adds.
	maxPost = 4 << 20
	// maxSkew is how far a post's time may be from now. An older one may be a copy sent again.
	maxSkew = 5 * time.Minute
	// sendWithin is how long the push service may take. Myllra gives up on a post after 10 seconds.
	sendWithin = 8 * time.Second
)

// Hook takes what Myllra posts to a device's webhook, and hands the notes in it on.
type Hook struct {
	Keys   *Keys
	Sender *Sender
	// App is the app's own address, without a slash at its end.
	App string
	Log *slog.Logger
	// Now is time.Now, but in tests.
	Now func() time.Time
}

// ServeHTTP answers as Myllra understands it (SPEC.md, "Webhooks"): 2xx when the messages are dealt
// with, also when none was worth a note; anything else to be sent them again later.
func (h *Hook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		refuse(w, http.StatusUnauthorized)
		return
	}
	grant, secret, err := h.Keys.Open(token)
	if err != nil {
		// Sealed under a secret the gateway no longer has. The app makes a new one when it next opens.
		refuse(w, http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPost))
	if err != nil {
		refuse(w, http.StatusBadRequest)
		return
	}
	if !h.signed(r, secret, body) {
		refuse(w, http.StatusUnauthorized)
		return
	}
	var d api.WebhookDelivery
	if err := json.Unmarshal(body, &d); err != nil {
		refuse(w, http.StatusBadRequest)
		return
	}
	notes := Compose(&grant, &d, h.App, h.now())
	err = h.sendAll(r.Context(), &grant.Subscription, notes)
	if err != nil {
		h.Log.Warn("push not sent", "webhook", d.WebhookID, "notes", len(notes), "reason", err.Error())
	}
	switch {
	case errors.Is(err, ErrGone):
		refuse(w, http.StatusGone)
	case errors.Is(err, ErrBusy):
		refuse(w, http.StatusServiceUnavailable)
	default:
		// A note the service will never take must not hold up those after it.
		w.WriteHeader(http.StatusNoContent)
	}
}

func refuse(w http.ResponseWriter, status int) { http.Error(w, http.StatusText(status), status) }

func (h *Hook) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Hook) signed(r *http.Request, secret string, body []byte) bool {
	at, err := strconv.ParseInt(r.Header.Get(api.WebhookTimestampHeader), 10, 64)
	if err != nil || h.now().Sub(time.Unix(at, 0)).Abs() > maxSkew {
		return false
	}
	return hmac.Equal([]byte(r.Header.Get(api.WebhookSignatureHeader)), []byte(api.WebhookSignature(secret, at, body)))
}

// sendAll sends the notes at once, and gives the error that decides the answer: a subscription that
// is gone, or else a note to try again. A note that goes out twice for it takes its own place.
func (h *Hook) sendAll(ctx context.Context, sub *Subscription, notes []Note) error {
	ctx, cancel := context.WithTimeout(ctx, sendWithin)
	defer cancel()
	errs := make([]error, len(notes))
	var wg sync.WaitGroup
	for i := range notes {
		wg.Go(func() { errs[i] = h.Sender.Send(ctx, sub, &notes[i]) })
	}
	wg.Wait()
	for _, kind := range []error{ErrGone, ErrBusy, ErrRefused} {
		for _, err := range errs {
			if errors.Is(err, kind) {
				return err
			}
		}
	}
	return nil
}
