// Package gate is the partner outbound gate's plain logic (src/server/gate.rs): Layer 1 (the
// deterministic allowlist and the secret and PII scanners), masking, and the Classifier
// interface for Layer 2 with the stub the server ships. Myllra holds no intelligence: the
// server never calls an LLM, so StubClassifier is the only classifier in this repository.
package gate
