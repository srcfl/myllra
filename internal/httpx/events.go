package httpx

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// LastEventID is the first Last-Event-ID as a number. Ignore a missing or invalid one.
func LastEventID(h http.Header) *int64 {
	id, err := strconv.ParseInt(strings.Trim(h.Get("Last-Event-ID"), " \t"), 10, 64)
	if err != nil {
		return nil
	}
	return &id
}

// endWithin is how long the end of a stream may take to go out.
const endWithin = 5 * time.Second

// ServeEvents sends REST or MCP events, with a comment after 15 quiet seconds.
// A send succeeds only once the whole message has been flushed to the client.
func ServeEvents(ctx context.Context, w http.ResponseWriter, method string, frame func(api.Message) []byte, run func(context.Context, func(api.Message) bool)) {
	// A context alone cannot interrupt a blocked socket write. Give each flush
	// a fresh request interval, without extending the lifetime of a feed.
	rc := http.NewResponseController(w)
	boundWrite := func() {
		deadline := time.Now().Add(35 * time.Second)
		if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
			deadline = end
		}
		_ = rc.SetWriteDeadline(deadline)
	}
	boundWrite()
	// net/http writes the end of the answer once this returns. A feed ends because its time is
	// up, and so is its write deadline then; without a new one the client would see the stream
	// break instead of end.
	defer func() { _ = rc.SetWriteDeadline(time.Now().Add(endWithin)) }()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if method == http.MethodHead {
		return
	}
	if rc.Flush() != nil {
		return
	}

	// Only the handler writes. The reader waits for the result of each write before
	// acking or handing over another message. Closing flushed reports a failed send.
	ctx, stop := context.WithCancel(ctx)
	out := make(chan api.Message)
	flushed := make(chan bool)
	var reader sync.WaitGroup
	reader.Go(func() {
		defer close(out)
		run(ctx, func(m api.Message) bool {
			select {
			case out <- m:
				return <-flushed
			case <-ctx.Done():
				return false
			}
		})
	})
	defer reader.Wait()
	defer stop()
	defer close(flushed)

	const every = 15 * time.Second
	quiet := time.NewTimer(every)
	defer quiet.Stop()
	for {
		var data []byte
		var message bool
		select {
		case m, open := <-out:
			if !open {
				return
			}
			data, message = frame(m), true
		case <-quiet.C:
			data = []byte(":\n\n")
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			return
		}
		boundWrite()
		if _, err := w.Write(data); err != nil || rc.Flush() != nil {
			return
		}
		if message {
			flushed <- true
		}
		quiet.Reset(every)
	}
}
