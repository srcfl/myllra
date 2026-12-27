package push

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/tlsx"
)

// Sender hands notes to the browsers' push services.
type Sender struct {
	vapid *Vapid
	http  *http.Client
	now   func() time.Time
	// anyHost lets tests use a push service on this machine.
	anyHost bool
}

// NewSender makes a Sender. anyHost is for tests alone: it lifts the list of known push services.
func NewSender(v *Vapid, anyHost bool) *Sender {
	return &Sender{
		vapid: v,
		http: &http.Client{
			Transport: tlsx.Transport(5 * time.Second),
			// A redirect could lead to a host that is not on the list.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:     time.Now,
		anyHost: anyHost,
	}
}

// Vapid is who the sender sends as.
func (s *Sender) Vapid() *Vapid { return s.vapid }

// AnyHost reports whether subscriptions to any host are taken, as in tests.
func (s *Sender) AnyHost() bool { return s.anyHost }

var (
	// ErrGone: the browser gave the subscription up, or it is not for this gateway's key. No later
	// note can reach it.
	ErrGone = errors.New("the push subscription is gone")
	// ErrBusy: the push service did not take the note now, and may later.
	ErrBusy = errors.New("the push service did not take the note")
	// ErrRefused: the push service will never take this note.
	ErrRefused = errors.New("the push service refused the note")
)

// keepFor is how long a push service keeps a note for a device it cannot reach.
const keepFor = 24 * time.Hour

// Send encrypts n for the browser of sub and posts it. Its errors are ErrGone, ErrBusy and ErrRefused,
// with the status but never the address, which is as good as a key.
func (s *Sender) Send(ctx context.Context, sub *Subscription, n *Note) error {
	// Checked again: the list may have changed since the grant was sealed.
	if sub.Check(s.anyHost) != nil {
		return ErrGone
	}
	plain, err := n.payload()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	body, err := encrypt(sub, plain)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	authorization, err := s.vapid.authorization(sub.Endpoint, s.now())
	if err != nil {
		return fmt.Errorf("%w: could not sign", ErrRefused)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return ErrGone
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", fmt.Sprint(int(keepFor.Seconds())))
	req.Header.Set("Topic", n.Tag)
	urgency := "normal"
	if n.Urgent {
		urgency = "high"
	}
	req.Header.Set("Urgency", urgency)
	resp, err := s.http.Do(req)
	if err != nil {
		// The error names the address; only its kind may be told.
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%w: it took too long", ErrBusy)
		}
		return fmt.Errorf("%w: it could not be reached", ErrBusy)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch code := resp.StatusCode; {
	case code >= 200 && code <= 299:
		return nil
	case code == http.StatusNotFound, code == http.StatusGone, code == http.StatusForbidden, code == http.StatusUnauthorized:
		return fmt.Errorf("%w (HTTP %d)", ErrGone, code)
	case code == http.StatusTooManyRequests, code >= 500:
		return fmt.Errorf("%w (HTTP %d)", ErrBusy, code)
	default:
		return fmt.Errorf("%w (HTTP %d)", ErrRefused, code)
	}
}
