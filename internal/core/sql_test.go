package core

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// rustStrings lists the string literals of a Rust source as Rust reads them: escapes resolved
// and a backslash at the end of a line eating the line break and the next line's indent.
func rustStrings(src string) []string {
	var out []string
	for i := 0; i < len(src); i++ {
		switch {
		case strings.HasPrefix(src[i:], "//"):
			if j := strings.IndexByte(src[i:], '\n'); j >= 0 {
				i += j
			} else {
				i = len(src)
			}
		case src[i] == '\'':
			// A char literal such as '"' must not open a string; a lifetime is left alone.
			if i+2 < len(src) && src[i+2] == '\'' {
				i += 2
			} else if i+3 < len(src) && src[i+1] == '\\' && src[i+3] == '\'' {
				i += 3
			}
		case src[i] == '"':
			var b strings.Builder
			j := i + 1
			for j < len(src) && src[j] != '"' {
				if src[j] != '\\' {
					b.WriteByte(src[j])
					j++
					continue
				}
				switch n := src[j+1]; n {
				case '\n':
					j += 2
					for j < len(src) && strings.IndexByte(" \t\n", src[j]) >= 0 {
						j++
					}
					continue
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case '0':
					b.WriteByte(0)
				default:
					b.WriteByte(n)
				}
				j += 2
			}
			out = append(out, b.String())
			i = j
		}
	}
	return out
}

// rustOps reads the string literals of src/server/ops/<name>.rs, and skips t once the Rust
// build is gone from the repository.
func rustOps(t *testing.T, name string) []string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "src", "server", "ops", name+".rs"))
	if os.IsNotExist(err) {
		t.Skip("the Rust build is gone; the SQL stands on its own now")
	}
	if err != nil {
		t.Fatal(err)
	}
	return rustStrings(string(src))
}

// The SQL this unit sends must be the Rust build's, byte for byte, where Go puts it together
// from shared parts.
func TestSQLIsTheRustBuilds(t *testing.T) {
	render := rustOps(t, "render")
	messages := rustOps(t, "messages")
	channels := rustOps(t, "channels")
	write := rustOps(t, "write")
	interpolate := func(lit string, order string) string {
		lit = strings.ReplaceAll(lit, "{MESSAGE_SELECT}", MessageSelect)
		return strings.ReplaceAll(lit, "{order}", order)
	}
	has := func(lits []string, want string) bool {
		return slices.ContainsFunc(lits, func(lit string) bool {
			return interpolate(lit, "asc") == want || interpolate(lit, "desc") == want
		})
	}
	for _, tc := range []struct {
		name string
		lits []string
		sql  string
	}{
		{"MESSAGE_SELECT", render, MessageSelect},
		{"CLAIM_SELECT", render, claimSelect},
		{"messages_by_ids", render, messagesByIDsSQL},
		{"message_by_id", render, messageByIDSQL},
		{"read, newest", messages, readMessagesSQL("desc")},
		{"read, after", messages, readMessagesSQL("asc")},
		{"get, replies", messages, repliesSQL},
		{"insert", write, insertMessageSQL},
		{"list channels", channels, channelInfoSelect("(c.kind = 'own' or agent_follows($1, c.id, c.kind))") +
			"          where agent_can_see_channel($1, $2, c.id, c.kind, c.owner_id, c.restricted)\n          order by c.name"},
		{"update topic", channels, channelInfoSelect("agent_follows($2, c.id, c.kind)") + "          where c.id = $1"},
	} {
		if !has(tc.lits, tc.sql) {
			t.Errorf("%s is not the Rust build's SQL:\n%s", tc.name, tc.sql)
		}
	}
}

func TestRustStrings(t *testing.T) {
	got := rustStrings(`let a = "x \"y\" \
        z\n"; // "not this"
let c = '"'; let d = "w";`)
	want := []string{"x \"y\" z\n", "w"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}
