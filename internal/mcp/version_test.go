package mcp

import (
	"net/http"
	"strings"
	"testing"
)

// version.rs: negotiate_keeps_a_known_version_and_else_offers_the_newest
func TestNegotiateKeepsAKnownVersionAndElseOffersTheNewest(t *testing.T) {
	for _, v := range supportedVersions {
		if got := negotiate(v); got != v {
			t.Errorf("%s: %s", v, got)
		}
	}
	for _, v := range []string{"2099-01-01", "", "2025-06-18 ", "2025-06-18\x00"} {
		if got := negotiate(v); got != "2025-11-25" {
			t.Errorf("%q: %s", v, got)
		}
	}
}

// version.rs: the_header_may_be_missing_or_a_known_version
func TestTheHeaderMayBeMissingOrAKnownVersion(t *testing.T) {
	if err := checkVersionHeader(http.Header{}); err != nil {
		t.Error(err)
	}
	for _, v := range supportedVersions {
		if err := checkVersionHeader(http.Header{versionHeader: {v}}); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	// Go's server files the header under its canonical name, however the client spelled it.
	if err := checkVersionHeader(http.Header{http.CanonicalHeaderKey("mcp-protocol-version"): {"2025-06-18"}}); err != nil {
		t.Error(err)
	}
}

// version.rs: any_other_value_is_400_invalid
func TestAnyOtherValueIs400Invalid(t *testing.T) {
	for _, v := range []string{"2099-01-01", "", "latest", "2025-06-18é", " 2025-06-18"} {
		err := checkVersionHeader(http.Header{versionHeader: {v}})
		if err == nil || err.Status != http.StatusBadRequest || err.Code != "invalid" || !strings.Contains(err.Message, "2025-11-25") {
			t.Errorf("%q: %+v", v, err)
		}
	}
	// The first value counts.
	if err := checkVersionHeader(http.Header{versionHeader: {"1999-01-01", "2025-06-18"}}); err == nil {
		t.Error("a bad first value passed")
	}
}
