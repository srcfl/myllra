package api

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/srcfl/myllra/internal/jsonx"
)

// serdeCase is one case of testdata/serde_golden.json, written by jsonx's serde oracle
// (internal/jsonx/testdata/serde-oracle at the tag go-port-rust-oracle) from src/api.rs itself:
// what serde_json::from_slice, or
// axum's Query, made of the input, as the value written back by serde_json or the error's text.
type serdeCase struct {
	Mode   string  `json:"mode"`
	Target string  `json:"target"`
	Input  string  `json:"input"`
	OK     *string `json:"ok"`
	Err    *string `json:"err"`
}

func newOf[T any]() any { return new(T) }

var serdeTargets = map[string]func() any{
	"PostRequest":               newOf[PostRequest],
	"AckRequest":                newOf[AckRequest],
	"ClaimRequest":              newOf[ClaimRequest],
	"DoneRequest":               newOf[DoneRequest],
	"CreateChannelRequest":      newOf[CreateChannelRequest],
	"UpdateChannelRequest":      newOf[UpdateChannelRequest],
	"CreateHookRequest":         newOf[CreateHookRequest],
	"CreatePersonRequest":       newOf[CreatePersonRequest],
	"CreateOwnedAgentRequest":   newOf[CreateOwnedAgentRequest],
	"CreateAgentRequest":        newOf[CreateAgentRequest],
	"SetScopesRequest":          newOf[SetScopesRequest],
	"CreateKeyRequest":          newOf[CreateKeyRequest],
	"TakeLeaseRequest":          newOf[TakeLeaseRequest],
	"SetSkillRequest":           newOf[SetSkillRequest],
	"UpdateAgentProfileRequest": newOf[UpdateAgentProfileRequest],
	"SetDefaultAgentRequest":    newOf[SetDefaultAgentRequest],
	"MergePersonRequest":        newOf[MergePersonRequest],
	"CreateWebhookRequest":      newOf[CreateWebhookRequest],
	"CreatePartnerRequest":      newOf[CreatePartnerRequest],
	"PartnerAllowlist":          newOf[PartnerAllowlist],
	"UpdatePartnerSideRequest":  newOf[UpdatePartnerSideRequest],
	"GateReleaseRequest":        newOf[GateReleaseRequest],
	"GateMaskRequest":           newOf[GateMaskRequest],
	"GateStopRequest":           newOf[GateStopRequest],
	"ReadQuery":                 newOf[ReadQuery],
	"WaitQuery":                 newOf[WaitQuery],
	"StreamQuery":               newOf[StreamQuery],
	"OpenQuery":                 newOf[OpenQuery],
	"WhoQuery":                  newOf[WhoQuery],
	"LeasesQuery":               newOf[LeasesQuery],
	"AuditQuery":                newOf[AuditQuery],
	"AdminSessionsQuery":        newOf[AdminSessionsQuery],
	"RouteQuery":                newOf[RouteQuery],
	"RoutingFeedbackQuery":      newOf[RoutingFeedbackQuery],
	"GateQueueQuery":            newOf[GateQueueQuery],
}

// TestRequestTypesReadLikeSerde reads the request bodies and query strings of the REST API as the
// Rust build did: the same fields required, the same defaults, and the same error texts, which
// reach the caller inside the 400's message.
func TestRequestTypesReadLikeSerde(t *testing.T) {
	raw, err := os.ReadFile("testdata/serde_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []serdeCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		name := c.Mode + " " + c.Target + " " + c.Input
		newTarget, ok := serdeTargets[c.Target]
		if !ok {
			t.Errorf("%s: no Go type", name)
			continue
		}
		target := newTarget()
		switch c.Mode {
		case "slice":
			err = jsonx.DecodeStrict([]byte(c.Input), target, jsonx.DecodeOptions{})
		case "query":
			err = jsonx.DecodeQuery(c.Input, target)
		default:
			t.Fatalf("%s: mode %s", name, c.Mode)
		}
		switch {
		case c.Err != nil:
			if err == nil || err.Error() != *c.Err {
				t.Errorf("%s:\n got  %v\n want %s", name, err, *c.Err)
			}
		case err != nil:
			t.Errorf("%s:\n got err %v\n want ok  %s", name, err, *c.OK)
		default:
			if got := string(jsonx.MustMarshal(target)); got != *c.OK {
				t.Errorf("%s:\n got  %s\n want %s", name, got, *c.OK)
			}
		}
	}
}
