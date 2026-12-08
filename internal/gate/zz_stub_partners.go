package gate

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
)

// PIIMask replaces PII in a masked text.
const PIIMask = "[pii removed]"

// SensitiveKind tells secrets from PII.
type SensitiveKind int

const (
	KindSecret SensitiveKind = iota
	KindPII
)

// SensitiveFinding is one secret or PII span. Its String omits the range.
type SensitiveFinding struct {
	Start, End int
	Kind       SensitiveKind
	// Shape is a human-safe description; it never holds the matched text.
	Shape string
}

// Layer1Result is the verdict of the deterministic layer.
type Layer1Result struct {
	Verdict api.GateVerdict
	Reasons []string
}

// ClassifyRequest is what Layer 2 sees of a message.
type ClassifyRequest struct {
	PartnerOrg, Channel, AuthorAgent, AuthorOwner, Text string
	Allowlist                                           api.PartnerAllowlist
	Layer1Verdict                                       api.GateVerdict
	Layer1Reasons                                       []string
}

// ClassifyOutcome is a Layer 2 decision.
type ClassifyOutcome struct {
	Verdict api.GateVerdict
	// MaskedText is the suggested replacement when Verdict is mask.
	MaskedText *string
	// Reasons are secret-free lines for the audit log and the approval queue.
	Reasons []string
	// Classifier names the implementation.
	Classifier string
}

// Classifier is gate Layer 2.
type Classifier interface {
	Name() string
	Classify(ctx context.Context, req ClassifyRequest) ClassifyOutcome
}

// StubClassifier is the only classifier the server ships: it passes Layer 1's verdict on.
type StubClassifier struct{}

func (StubClassifier) Name() string { panic("not ported: partners") }
func (StubClassifier) Classify(ctx context.Context, req ClassifyRequest) ClassifyOutcome {
	panic("not ported: partners")
}

// Evaluation is the gate's decision on one outbound message.
type Evaluation struct {
	Verdict             api.GateVerdict
	SuggestedMaskedText *string
	Reasons             []string
	Classifier          string
}

// ValidateAllowlist checks and normalises an allowlist an admin sets.
func ValidateAllowlist(raw api.PartnerAllowlist) (api.PartnerAllowlist, error) {
	panic("not ported: partners")
}

// ScanSensitive lists the secret and PII spans in text.
func ScanSensitive(text string) []SensitiveFinding { panic("not ported: partners") }

// MaskSensitive replaces every secret and PII span in text.
func MaskSensitive(text string) string { panic("not ported: partners") }

// EvaluateLayer1 runs the deterministic layer.
func EvaluateLayer1(text string, allowlist api.PartnerAllowlist) Layer1Result {
	panic("not ported: partners")
}

// EvaluateOutbound runs Layer 1, then Layer 2 unless Layer 1 said red. Layer 2 never turns a
// Layer 1 red into anything milder.
func EvaluateOutbound(ctx context.Context, c Classifier, partnerOrg, channel, authorAgent, authorOwner, text string, allowlist api.PartnerAllowlist) Evaluation {
	panic("not ported: partners")
}
