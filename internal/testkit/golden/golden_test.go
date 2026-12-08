package golden

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

// Answer gives the oracle's three shapes, and Same accepts a result written in any key order.
func TestAnswerHasTheOraclesShapes(t *testing.T) {
	for _, tc := range []struct {
		got  any
		want string
	}{
		{Answer(7, nil), `{"ok":7}`},
		{Unit(nil), `{"ok":null}`},
		{Unit(errors.New("no")), `{"err":"no"}`},
		{Unit(apierr.Invalid("Bad.")), `{"err":{"code":"invalid","message":"Bad.","status":400}}`},
	} {
		c := Case{Fn: "f", Out: json.RawMessage(tc.want), t: t}
		c.Same(tc.got)
	}
}
