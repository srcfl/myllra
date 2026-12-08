package core

import "testing"

func TestRequireScope(t *testing.T) {
	c := &Caller{Scopes: []string{"read"}}
	if c.RequireScope("read") != nil {
		t.Fatal("read is held")
	}
	err := c.RequireScope("write")
	if err == nil || err.Error() != `forbidden: This agent or token lacks the "write" scope.` {
		t.Fatal(err)
	}
}

func TestValidateScopesText(t *testing.T) {
	err := ValidateScopes([]string{"read", "fly\n"})
	if err == nil || err.Error() != `invalid: Unknown scope "fly\n"; allowed scopes are read, write, hooks, channels, agents.` {
		t.Fatal(err)
	}
	if ValidatePartnerScopes(nil) == nil || ValidatePartnerScopes([]string{"hooks"}) == nil {
		t.Fatal("partner scopes")
	}
}
