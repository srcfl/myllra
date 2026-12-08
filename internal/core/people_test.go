package core

import (
	"strings"
	"testing"
)

// The SQL of people is the Rust build's, byte for byte, where Go puts it together from parts:
// the sessions select around webhooks' unanswered!() and the awaiting count around claims'
// CLOSED.
func TestPeopleSQLIsTheRustBuilds(t *testing.T) {
	src := rustSource(t, "people")
	for name, sql := range map[string]string{
		"persons":              personsSQL,
		"agents":               personAgentsSQL,
		"sessions, head":       personSessionsHead,
		"sessions, tail":       personSessionsTail,
		"skills":               personSkillsSQL,
		"awaiting":             awaitingHead + "{CLOSED}" + awaitingTail,
		"catalog persons":      catalogPersonsSQL,
		"catalog agents":       catalogAgentsSQL,
		"catalog skills":       catalogSkillsSQL,
		"person by handle":     personIDByHandleSQL,
		"me, follows":          meFollowsSQL,
		"me, follows_all":      meFollowsAllSQL,
		"profile, description": updateDescriptionSQL,
	} {
		if !strings.Contains(src, `"`+sql+`"`) {
			t.Errorf("%s is not the Rust build's SQL:\n%s", name, sql)
		}
	}
}
