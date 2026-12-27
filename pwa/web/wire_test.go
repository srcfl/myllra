package web_test

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

// The app has types of its own for what Myllra sends. test/wire.ts has samples of them, which the
// TypeScript compiler checks. Here each goes through the Go type and must come back whole, so a field
// that is renamed, or changes its type, fails here and not on someone's phone. A field that is new in
// Go is no concern of the app's.
func TestTheAppsTypesAreTheServers(t *testing.T) {
	types := map[string]any{
		"Message": &api.Message{}, "Channel": &api.ChannelInfo{}, "Person": &api.PersonInfo{}, "Me": &api.Me{},
		"PostRequest": &api.PostRequest{}, "PostResponse": &api.PostResponse{},
	}
	src, err := os.ReadFile("test/wire.ts")
	if err != nil {
		t.Fatal(err)
	}
	samples := regexp.MustCompile(`(?ms)^export const (full|least|hook)(\w+): [^=]+ = (\{.*?\});$`).FindAllStringSubmatch(string(src), -1)
	seen := map[string]bool{}
	for _, m := range samples {
		kind, name, text := m[1], m[2], m[3]
		goType := types[name]
		if goType == nil {
			t.Errorf("%s: no Go type is named for it", name)
			continue
		}
		seen[name] = true
		var want map[string]any
		if err := json.Unmarshal([]byte(text), &want); err != nil {
			t.Errorf("%s%s is no JSON: %v", kind, name, err)
			continue
		}
		v := reflect.New(reflect.TypeOf(goType).Elem()).Interface()
		if kind != "least" {
			if err := json.Unmarshal([]byte(text), v); err != nil {
				t.Errorf("%s%s: %v", kind, name, err)
				continue
			}
		}
		// What the server writes for a "least" one is the empty value: what it leaves out then, the app
		// may not count on.
		var got map[string]any
		if err := json.Unmarshal(jsonx.MustMarshal(v), &got); err != nil {
			t.Fatal(err)
		}
		for _, missing := range within(want, got, name, kind == "least") {
			t.Errorf("%s%s: %s", kind, name, missing)
		}
	}
	for name := range types {
		if !seen[name] {
			t.Errorf("test/wire.ts has no %s", name)
		}
	}
}

// within says what of want is not in got: a field, or unless only names count, its value.
func within(want, got any, at string, namesOnly bool) (missing []string) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{at + " is no object in Go"}
		}
		for k, v := range w {
			if _, ok := g[k]; !ok {
				missing = append(missing, at+"."+k+" does not come from Go")
			} else {
				missing = append(missing, within(v, g[k], at+"."+k, namesOnly)...)
			}
		}
	case []any:
		g, ok := got.([]any)
		if !ok || !namesOnly && len(g) != len(w) {
			return []string{at + " is another list in Go"}
		}
		for i := range min(len(w), len(g)) {
			missing = append(missing, within(w[i], g[i], at, namesOnly)...)
		}
	default:
		if namesOnly && reflect.TypeOf(want) != reflect.TypeOf(got) || !namesOnly && !reflect.DeepEqual(want, got) {
			missing = append(missing, at+" is not the same in Go: "+strings.TrimSpace(string(jsonx.MustMarshal(got))))
		}
	}
	return missing
}
