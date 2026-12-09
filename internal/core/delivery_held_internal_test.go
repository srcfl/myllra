package core

import "testing"

func TestDeliveryHeldCursorsLiveWhileASessionIsHeld(t *testing.T) {
	h := &heldCursors{}
	a, b := sessionKey{1, "laptop"}, sessionKey{1, "ci"}
	if got := h.raise(a, 5); got != 5 || h.at(a) != 0 {
		t.Fatalf("a session no one holds keeps nothing: raise %d, at %d", got, h.at(a))
	}
	first := h.hold(a)
	second := h.hold(a)
	if got := h.raise(a, 7); got != 7 {
		t.Errorf("raise to 7 gave %d", got)
	}
	if got := h.raise(a, 6); got != 7 || h.at(a) != 7 {
		t.Errorf("a raise never moves back: %d, at %d", got, h.at(a))
	}
	if h.at(b) != 0 {
		t.Errorf("another session sees %d", h.at(b))
	}
	first()
	if h.at(a) != 7 {
		t.Errorf("one holder left, and the cursor is at %d", h.at(a))
	}
	second()
	if h.at(a) != 0 || len(h.held) != 0 {
		t.Errorf("no holder left, and %d entries remain at %d", len(h.held), h.at(a))
	}

	var none *heldCursors
	release := none.hold(a)
	if got := none.raise(a, 3); got != 3 || none.at(a) != 0 {
		t.Errorf("nil keeps nothing: raise %d, at %d", got, none.at(a))
	}
	release()
}
