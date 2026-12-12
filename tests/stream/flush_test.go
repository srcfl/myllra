package stream_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/httpapi"
	"github.com/srcfl/myllra/internal/mcp"
	"github.com/srcfl/myllra/internal/testkit"
)

// Like a socket whose buffer accepts the write but fails on flush.
type failedFlush struct {
	*httptest.ResponseRecorder
	failAt string
	failed bool
}

func (w *failedFlush) FlushError() error {
	if strings.Contains(w.Body.String(), w.failAt) {
		w.failed = true
		return io.ErrClosedPipe
	}
	return nil
}

// Run the real handlers against Postgres, with a writer we can break at an exact event.
// A successful first message must be acked even when the second in the same batch fails.
func TestStreamOnlyAcksFlushedMessages(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	reader := srv.PersonWithAgent(t, "alice", "alice-a")
	writer := srv.NewAgent(t, "alice-b", "alice")
	svc := core.New(core.Deps{DB: srv.DB, Hub: db.NewHub(), Limits: core.DefaultLimits()})
	authn := auth.New(svc, auth.Config{AuthFailLimit: 60})
	h := httpapi.NewHandler(httpapi.Deps{Svc: svc, Auth: authn, MCP: mcp.Handler(mcp.Deps{Svc: svc, Auth: authn})})
	for _, path := range []string{"stream?ack=true", "/mcp?ack=true"} {
		t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
			a := reader.Session(t.Name())
			a.StartCursor(t)
			first := writer.Say(t, "own", "first")
			second := writer.Say(t, "own", "second")
			writer.Say(t, "own", "third")
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			r := a.Request(t, http.MethodGet, path, nil).WithContext(ctx)
			r.Header.Set("Accept", "text/event-stream")
			w := &failedFlush{ResponseRecorder: httptest.NewRecorder(), failAt: fmt.Sprintf("id: %d\n", second.ID)}
			h.ServeHTTP(w, r)
			if !w.failed || ctx.Err() != nil {
				t.Errorf("stream did not stop on flush failure (status %d, failed %v, context %v)", w.Code, w.failed, ctx.Err())
			}
			if !testkit.Eventually(soon, func() bool { return svc.Limits.Streams.TotalActive() == 0 }) {
				t.Fatal("stream slot still held")
			}
			if got := srv.AckedID(t, "alice-a", t.Name()); got != first.ID {
				t.Errorf("acked through %d, want only %d", got, first.ID)
			}
			if got := a.Wait(t, "timeout=0").Messages; len(got) != 2 || got[0].ID != second.ID {
				t.Error("the unflushed messages must still be waiting")
			}
		})
	}
}
