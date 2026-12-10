package keeper

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
)

// fakeMyllra answers the calls a piece of keeper work makes, and records them as
// "METHOD /path session".
type fakeMyllra struct {
	mu     sync.Mutex
	calls  []string
	bodies map[string]string
	// leaseErr and claimErr, when set, are what a take and a claim answer, with status 409 or
	// what status says.
	leaseErr, claimErr string
	claimStatus        int
	// message is what GET messages/4 answers.
	message api.Message
}

func newFakeMyllra(t *testing.T) (*fakeMyllra, *client.Client) {
	t.Helper()
	f := &fakeMyllra{bodies: map[string]string{}, message: testAsk()}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	var c *client.Client
	var err error
	if c, err = client.New(srv.URL, "myllra_sk_test", "keeper"); err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fakeMyllra) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	route := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.calls = append(f.calls, route+" "+r.Header.Get(api.SessionHeader))
	f.bodies[route] = string(body)
	leaseErr, claimErr, claimStatus, message := f.leaseErr, f.claimErr, f.claimStatus, f.message
	f.mu.Unlock()

	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(jsonx.MustMarshal(v))
	}
	refuse := func(status int, code string) {
		if status == 0 {
			status = http.StatusConflict
		}
		answer(status, api.ErrorBody{Error: api.ErrorDetail{Code: code, Message: "No: " + code + "."}})
	}
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	switch {
	case route == "POST /api/v1/leases" && leaseErr != "":
		refuse(0, leaseErr)
	case route == "POST /api/v1/leases":
		answer(200, api.LeaseResponse{Lease: api.Lease{ID: 9, Resource: "myllra:ci", Agent: "myllra-keeper",
			Owner: "fredrik", Session: r.Header.Get(api.SessionHeader), TakenAt: at, RenewedAt: at, ExpiresAt: at}})
	case route == "POST /api/v1/messages/4/claim" && claimErr != "":
		refuse(claimStatus, claimErr)
	case route == "POST /api/v1/messages/4/claim":
		answer(200, api.ClaimResponse{Claim: api.Claim{MessageID: 4, Agent: "myllra-keeper", Owner: "fredrik",
			Session: r.Header.Get(api.SessionHeader), State: api.ClaimHeld, ClaimedAt: at, ExpiresAt: at}})
	case route == "GET /api/v1/messages/4":
		answer(200, api.MessageResponse{Message: message, Replies: []api.Message{}})
	case route == "POST /api/v1/channels/ops/messages":
		answer(201, api.PostResponse{Message: testAsk()})
	case route == "POST /api/v1/messages/4/done":
		answer(200, api.DoneResponse{Message: testAsk(), Claim: api.Claim{MessageID: 4, Agent: "myllra-keeper",
			Owner: "fredrik", Session: r.Header.Get(api.SessionHeader), State: api.ClaimDone, ClaimedAt: at, ExpiresAt: at}})
	case route == "DELETE /api/v1/leases/9", route == "POST /api/v1/messages/4/release":
		w.WriteHeader(http.StatusNoContent)
	default:
		refuse(404, "not_found")
	}
}

func (f *fakeMyllra) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeMyllra) body(route string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[route]
}

func testAsk() api.Message {
	return api.Message{
		ID:        4,
		Channel:   "ops",
		Author:    api.Author{Kind: api.AuthorAgent, Handle: "fredrik-agy", Name: "Agy", Owner: "fredrik", Session: "mac/x"},
		Text:      "CI on main failed",
		Ask:       true,
		Mentions:  []string{},
		CreatedAt: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
	}
}

func testJob() Job {
	return Job{Kind: "ci", Ask: testAsk(), Lease: "myllra:ci", LeaseNote: strings.Repeat("é", 130), Brief: "do it"}
}

func TestSessionForIsBelowTheKeepers(t *testing.T) {
	job := testJob()
	if got := SessionFor("keeper", &job); got != "keeper/ci-4" {
		t.Fatal(got)
	}
}

func TestBeginLeasesThenClaimsInTheJobsOwnSession(t *testing.T) {
	f, c := newFakeMyllra(t)
	begun, skip := Begin(context.Background(), c, "keeper", testJob())
	if skip != nil {
		t.Fatalf("%+v", skip)
	}
	if begun.session != "keeper/ci-4" || begun.leaseID != 9 {
		t.Fatalf("%+v", begun)
	}
	want := []string{"POST /api/v1/leases keeper/ci-4", "POST /api/v1/messages/4/claim keeper/ci-4"}
	if got := f.seen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q", got)
	}
	if got := f.body("POST /api/v1/leases"); got != `{"resource":"myllra:ci","note":"`+strings.Repeat("é", 120)+`","ttl_seconds":1800}` {
		t.Fatal(got)
	}
	if got := f.body("POST /api/v1/messages/4/claim"); got != "{}" {
		t.Fatal(got)
	}
}

func TestBeginSkipsWhatItCannotTake(t *testing.T) {
	for _, tc := range []struct {
		name, leaseErr, claimErr string
		claimStatus              int
		kind                     string
		released                 bool
	}{
		{"leased", api.CodeLeased, "", 0, SkipLeased, false},
		{"claimed", "", api.CodeClaimed, 0, SkipTaken, true},
		{"done", "", api.CodeAlreadyDone, 0, SkipTaken, true},
		{"awaiting a person", "", api.CodeAwaitingPerson, 0, SkipTaken, true},
		{"server error", "", "internal", 500, SkipFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFakeMyllra(t)
			f.leaseErr, f.claimErr, f.claimStatus = tc.leaseErr, tc.claimErr, tc.claimStatus
			var skip *Skip
			var begun *Begun
			begun, skip = Begin(context.Background(), c, "keeper", testJob())
			if begun != nil || skip == nil {
				t.Fatalf("%+v %+v", begun, skip)
			}
			if skip.Kind != tc.kind {
				t.Fatalf("%+v", skip)
			}
			if (skip.Kind == SkipTaken) != (skip.Text == "") {
				t.Fatalf("%+v", skip)
			}
			if tc.kind == SkipLeased && !strings.Contains(skip.Text, "No: leased.") {
				t.Fatalf("%+v", skip)
			}
			released := strings.Contains(strings.Join(f.seen(), "|"), "DELETE /api/v1/leases/9 keeper/ci-4")
			if released != tc.released {
				t.Fatalf("%q", f.seen())
			}
		})
	}
}

// begin is a job the keeper holds, with a place whose worker is fake.
func begin(t *testing.T, f *fakeMyllra, c *client.Client, dispatch func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure)) (*Begun, Place, *bytes.Buffer) {
	t.Helper()
	var begun *Begun
	var skip *Skip
	if begun, skip = Begin(context.Background(), c, "keeper", testJob()); skip != nil {
		t.Fatalf("%+v", skip)
	}
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
	var notes bytes.Buffer
	route := bridge.Route{Name: "keeper", Adapter: bridge.AdapterExec, Command: []string{"/bin/true"}}
	return begun, Place{Route: route, Agent: "myllra-keeper", StateDir: "/s", stderr: &notes, dispatch: dispatch}, &notes
}

func exited(code int32) bridge.WorkerEnd { return bridge.WorkerEnd{Kind: "exited", Code: &code} }

func TestRunJobLeavesAnAskTheWorkerClosed(t *testing.T) {
	for name, set := range map[string]func(*api.Message){
		"done":            func(m *api.Message) { m.Claim = &api.Claim{Agent: "myllra-keeper", State: api.ClaimDone} },
		"awaiting person": func(m *api.Message) { m.Claim = &api.Claim{Agent: "myllra-keeper", State: api.ClaimAwaitingPerson} },
		"acked": func(m *api.Message) {
			fredrik := "fredrik"
			m.AckedBy = &fredrik
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newFakeMyllra(t)
			set(&f.message)
			var got bridge.DispatchRequest
			begun, place, notes := begin(t, f, c, func(_ context.Context, req bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
				got = req
				return bridge.DispatchOutcome{End: exited(0)}, nil
			})
			var report Report
			report = RunJob(context.Background(), begun, place)
			if !report.Done || report.Kind != "ci" || report.AskID != 4 || report.End.Kind != "exited" {
				t.Fatalf("%+v", report)
			}
			if calls := strings.Join(f.seen(), "|"); calls != "GET /api/v1/messages/4 keeper/ci-4|DELETE /api/v1/leases/9 keeper/ci-4" {
				t.Fatal(calls)
			}
			if got.ListenerAgent != "myllra-keeper" || got.ListenerSession != "keeper/ci-4" || got.ThreadKey != "ci-4" ||
				got.ThreadID == "" || got.IsResume || got.Msg.ID != 4 || got.Brief == nil || *got.Brief != "do it" ||
				got.StateDir != "/s" || got.Workdir != nil {
				t.Fatalf("%+v", got)
			}
			if notes.Len() != 0 {
				t.Fatal(notes.String())
			}
		})
	}
}

func TestRunJobHandsBackAnAskTheWorkerLeftOpen(t *testing.T) {
	f, c := newFakeMyllra(t)
	f.message.Claim = &api.Claim{Agent: "MYLLRA-Keeper", State: api.ClaimHeld}
	kept := "/s/worktrees/keeper/msg-4"
	begun, place, notes := begin(t, f, c, func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
		return bridge.DispatchOutcome{}, &bridge.DispatchFailure{Message: "worker\x1b[2J ended", End: exited(3), KeptWorktree: &kept}
	})
	var report Report
	report = RunJob(context.Background(), begun, place)
	if report.Done || report.End.Kind != "exited" || *report.End.Code != 3 {
		t.Fatalf("%+v", report)
	}
	want := "GET /api/v1/messages/4 keeper/ci-4|POST /api/v1/messages/4/release keeper/ci-4|" +
		"POST /api/v1/channels/ops/messages keeper/ci-4|DELETE /api/v1/leases/9 keeper/ci-4"
	if calls := strings.Join(f.seen(), "|"); calls != want {
		t.Fatal(calls)
	}
	post := f.body("POST /api/v1/channels/ops/messages")
	text := "My worker ended (exit code 3) without closing this ask. I released it, so someone else can take it. " +
		"It left changes; the worktree is at " + kept + " for session keeper/ci-4."
	if !strings.HasPrefix(post, `{"text":"`+text+`","reply_to":4,"ask":false,"client_id":"keeper-end-4-`) {
		t.Fatal(post)
	}
	for _, want := range []string{
		"myllra keeper: the worker for #4 failed: worker",
		"myllra keeper: kept the worktree for #4 at " + kept + ": it has changes or commits no remote holds\n",
	} {
		if !strings.Contains(notes.String(), want) {
			t.Errorf("no %q in %q", want, notes.String())
		}
	}
	if strings.Contains(notes.String(), "\x1b") {
		t.Errorf("a control character got through: %q", notes.String())
	}
}

// Ask #311: a routing ask whose worker timed out was released for someone else, but no one takes
// the keeper's own asks, so it stayed open for good.
func TestRunJobClosesItsOwnAskTheWorkerLeftOpen(t *testing.T) {
	f, c := newFakeMyllra(t)
	f.message.Author = api.Author{Kind: api.AuthorAgent, Handle: "myllra-keeper", Name: "myllra-keeper", Owner: "fredrik", Session: "keeper"}
	f.message.Claim = &api.Claim{Agent: "myllra-keeper", State: api.ClaimHeld}
	begun, place, notes := begin(t, f, c, func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
		return bridge.DispatchOutcome{End: bridge.WorkerEnd{Kind: "timed_out", Secs: 3600}}, nil
	})
	place.Escalation = "@fredrik"
	report := RunJob(context.Background(), begun, place)
	if report.Done || report.End.Kind != "timed_out" {
		t.Fatalf("%+v", report)
	}
	want := "GET /api/v1/messages/4 keeper/ci-4|POST /api/v1/messages/4/done keeper/ci-4|DELETE /api/v1/leases/9 keeper/ci-4"
	if calls := strings.Join(f.seen(), "|"); calls != want {
		t.Fatal(calls)
	}
	text := "My worker ended (timed out after 3600 s) without closing this ask. No one else takes the keeper's own " +
		"asks, so I close it; what the worker found is in this thread. @fredrik: take it up if it still matters."
	if body := f.body("POST /api/v1/messages/4/done"); body != `{"text":"`+text+`"}` {
		t.Fatal(body)
	}
	if notes.Len() != 0 {
		t.Fatal(notes.String())
	}
}

func TestAnUnfinishedOwnAskNamesTheWorktreeItKept(t *testing.T) {
	kept := "/s/worktrees/keeper/msg-4"
	end := exited(1)
	text := Unfinished(&end, &kept, "keeper/routing-4", "")
	if strings.Contains(text, "@") || strings.Contains(text, "take it up") ||
		!strings.HasSuffix(text, "the worktree is at /s/worktrees/keeper/msg-4 for session keeper/routing-4.") {
		t.Fatal(text)
	}
}

func TestRunJobLeavesAnAskSomeoneElseHolds(t *testing.T) {
	for name, claim := range map[string]*api.Claim{
		"someone else": {Agent: "fredrik-agy", State: api.ClaimHeld},
		"no claim":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newFakeMyllra(t)
			f.message.Claim = claim
			begun, place, _ := begin(t, f, c, func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
				return bridge.DispatchOutcome{End: exited(0)}, nil
			})
			var report Report
			report = RunJob(context.Background(), begun, place)
			if report.Done {
				t.Fatalf("%+v", report)
			}
			if calls := strings.Join(f.seen(), "|"); calls != "GET /api/v1/messages/4 keeper/ci-4|DELETE /api/v1/leases/9 keeper/ci-4" {
				t.Fatal(calls)
			}
		})
	}
}

func TestRunJobRenewsTheClaimAndTheLeaseWhileTheWorkerRuns(t *testing.T) {
	f, c := newFakeMyllra(t)
	f.message.Claim = &api.Claim{Agent: "myllra-keeper", State: api.ClaimDone}
	renewed := func() bool {
		claims, leases := 0, 0
		for _, call := range f.seen() {
			claims += strings.Count(call, "POST /api/v1/messages/4/claim keeper/ci-4")
			leases += strings.Count(call, "POST /api/v1/leases keeper/ci-4")
		}
		return claims >= 2 && leases >= 2
	}
	begun, place, notes := begin(t, f, c, func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
		for deadline := time.Now().Add(5 * time.Second); !renewed() && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return bridge.DispatchOutcome{End: exited(0)}, nil
	})
	place.renewEvery = 2 * time.Millisecond
	RunJob(context.Background(), begun, place)
	if !renewed() {
		t.Fatalf("%q", f.seen())
	}
	if notes.Len() != 0 {
		t.Fatal(notes.String())
	}
}

func TestAWorkerWithAnUnreadableEnvFileDoesNotRun(t *testing.T) {
	f, c := newFakeMyllra(t)
	f.message.Claim = &api.Claim{Agent: "myllra-keeper", State: api.ClaimHeld}
	ran := false
	begun, place, notes := begin(t, f, c, func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
		ran = true
		return bridge.DispatchOutcome{}, nil
	})
	missing := filepath.Join(t.TempDir(), "keeper.env")
	place.EnvFile = &missing
	var report Report
	report = RunJob(context.Background(), begun, place)
	if ran || report.Done || report.End.Kind != "not_run" {
		t.Fatalf("%v %+v", ran, report)
	}
	if !strings.Contains(notes.String(), "myllra keeper: the worker for #4 failed: the worker's env_file: ") {
		t.Fatal(notes.String())
	}
	if post := f.body("POST /api/v1/channels/ops/messages"); !strings.Contains(post, "My worker ended (did not run) without closing this ask.") {
		t.Fatal(post)
	}
}

// work.rs a_handed_back_ask_says_how_the_worker_ended
func TestAHandedBackAskSaysHowTheWorkerEnded(t *testing.T) {
	text := HandedBack(&bridge.WorkerEnd{Kind: "timed_out", Secs: 3600}, nil, "keeper/ci-4")
	if !strings.Contains(text, "timed out after 3600 s") || !strings.Contains(text, "released it") {
		t.Fatal(text)
	}
	kept := "/s/worktrees/keeper/msg-4"
	end := exited(1)
	text = HandedBack(&end, &kept, "keeper/ci-4")
	if !strings.Contains(text, "/s/worktrees/keeper/msg-4 for session keeper/ci-4") {
		t.Fatal(text)
	}
}

func TestTheLeaseNoteIsCutAt120Characters(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"short":                  "short",
		strings.Repeat("a", 120): strings.Repeat("a", 120),
		strings.Repeat("a", 121): strings.Repeat("a", 120),
		strings.Repeat("😀", 200): strings.Repeat("😀", 120),
	} {
		job := Job{Lease: "x", LeaseNote: in}
		req := leaseRequest(&job)
		if *req.Note != want || *req.TTLSeconds != 1800 || req.Resource != "x" {
			t.Errorf("%q: %q", in, *req.Note)
		}
	}
}

func TestWorkerEnvWithoutAFileIsEmpty(t *testing.T) {
	vars, err := WorkerEnv(nil)
	if err != nil || len(vars.Pairs()) != 0 {
		t.Fatalf("%v %v", vars.Pairs(), err)
	}
}

func TestAgentsCompareWithoutASCIICase(t *testing.T) {
	if !asciiEqualFold("Myllra-Keeper", "myllra-keeper") || asciiEqualFold("myllra-keeper", "myllra-keepe") ||
		asciiEqualFold("é", "É") {
		t.Fatal("eq_ignore_ascii_case")
	}
}
