package keeper

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// state.rs handled_things_are_remembered_for_a_month
func TestHandledThingsAreRememberedForAMonth(t *testing.T) {
	now := time.Now()
	var s State
	s.MarkHandled("ci:1", now.Add(-40*24*time.Hour))
	s.MarkHandled("ask:2", now.Add(-2*24*time.Hour))
	s.MarkHandled("gate:3", now.Add(-rememberFor))
	s.Prune(now)
	if s.WasHandled("ci:1") || !s.WasHandled("ask:2") || !s.WasHandled("gate:3") {
		t.Fatalf("%v", s.Handled)
	}
}

// fullState is the state the Rust golden testdata/state_full.json was written from.
func fullState() State {
	at := func(y int, mo time.Month, d, h, mi, sec, ns int) time.Time {
		return time.Date(y, mo, d, h, mi, sec, ns, time.UTC)
	}
	ptr := func(t time.Time) *time.Time { return &t }
	cursor, run, alarm := int64(9), int64(101), int64(77)
	return State{
		Handled: map[string]time.Time{
			"ci:101": at(2026, 12, 6, 10, 4, 0, 0),
			"ask:42": at(2026, 12, 7, 8, 0, 1, 120_000_000),
			"gate:3": at(2026, 12, 7, 8, 0, 1, 123_456_789),
		},
		CI: CIState{Red: true, Tries: 2, Escalated: true, LastRun: &run},
		Health: HealthState{
			Fails:       3,
			FirstFailAt: ptr(at(2026, 12, 7, 9, 0, 0, 0)),
			DownSince:   ptr(at(2026, 12, 7, 9, 1, 0, 5_000)),
			Reason:      "HTTP 503 \"<down>\" & \u2028",
			AlarmID:     &alarm,
			Alerted:     true,
			DownSecs:    600,
		},
		RoutingCursor: &cursor,
		LastDigestAt:  ptr(at(2026, 12, 1, 0, 0, 0, 0)),
		Tally:         Tally{Found: 4, Took: 3, Done: 2, HandedBack: 1},
	}
}

func TestStateIsWrittenAsTheRustBuildWroteIt(t *testing.T) {
	for name, s := range map[string]State{"state_empty.json": {}, "state_full.json": fullState()} {
		got, err := jsonx.MarshalPretty(&s)
		if err != nil {
			t.Fatal(err)
		}
		if want := readTestdata(t, name); string(got) != want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
	}
}

// state.rs state_survives_a_round_trip_and_a_missing_file_is_empty
func TestStateSurvivesARoundTripAndAMissingFileIsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "keeper.json")
	if s, err := LoadState(path); err != nil || s.Handled != nil || s.CI != (CIState{}) || s.RoutingCursor != nil {
		t.Fatalf("%+v %v", s, err)
	}
	ported(t, func() {
		want := fullState()
		if err := SaveState(path, &want); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(path); string(b) != readTestdata(t, "state_full.json") {
			t.Fatalf("%s", b)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%v %v", info, err)
		}
		got, err := LoadState(path)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := jsonx.Marshal(&got)
		b, _ := jsonx.Marshal(&want)
		if string(a) != string(b) {
			t.Fatalf("\n got %s\nwant %s", a, b)
		}
	})
}

func TestStateThatIsNoStateSaysSo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keeper.json")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ported(t, func() {
		_, err := LoadState(path)
		if err == nil || err.Error() != path+" is not valid keeper state: expected value at line 1 column 1" {
			t.Fatalf("%v", err)
		}
	})
}
