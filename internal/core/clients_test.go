package core

import (
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/version"
)

func TestANilPolicyHasTheDefaults(t *testing.T) {
	var p *ClientPolicy
	if p.Latest() != version.Version || p.MinVersion() != DefaultMinClient || p.CanonicalURL() != nil {
		t.Fatal(p.Latest(), p.MinVersion(), p.CanonicalURL())
	}
	if !p.SameHost("anything.example") || p.NoticeOnce(1, "s", api.ClientUpdate{Status: api.ClientBehind}) {
		t.Fatal("a nil policy names an address or gives notices")
	}
	p.SetReleased("9.9.9")
}

// The pin wins over the releases feed, which wins over this build.
func TestLatestIsThePinElseTheFeedElseThisBuild(t *testing.T) {
	p := &ClientPolicy{}
	if p.Latest() != version.Version {
		t.Fatal(p.Latest())
	}
	p.SetReleased("v1.2.3")
	if p.Latest() != "1.2.3" {
		t.Fatal(p.Latest())
	}
	for _, bad := range []string{"", "latest", "1.2", "v"} {
		p.SetReleased(bad)
		if p.Latest() != "1.2.3" {
			t.Fatalf("%q replaced the release: %s", bad, p.Latest())
		}
	}
	p.Pinned = "2.0.0"
	if p.Latest() != "2.0.0" {
		t.Fatal(p.Latest())
	}
}

func TestStatusOf(t *testing.T) {
	p := &ClientPolicy{Min: "0.10.0", Pinned: "0.13.0"}
	for _, c := range []struct {
		current *string
		want    string
	}{
		{nil, api.ClientUnknown},
		{optText("not a version"), api.ClientUnknown},
		{optText("0.9.9"), api.ClientUnsupported},
		{optText("0.10.0"), api.ClientBehind},
		{optText("0.12.9"), api.ClientBehind},
		{optText("0.13.0"), api.ClientCurrent},
		{optText("0.14.0"), api.ClientCurrent},
	} {
		if got := p.StatusOf(c.current); got != c.want {
			t.Errorf("%s: %s, want %s", showText(c.current), got, c.want)
		}
	}
}

func TestSameHost(t *testing.T) {
	p := &ClientPolicy{Canonical: "https://Sourceful.Myllra.io"}
	for host, want := range map[string]bool{
		"sourceful.myllra.io":         true,
		"SOURCEFUL.myllra.io:443":     true,
		"":                            true,
		"sourceful.myllra.io:8443":    false,
		"myller.launch.sourceful.dev": false,
		"127.0.0.1:8787":              false,
	} {
		if got := p.SameHost(host); got != want {
			t.Errorf("%q: %t, want %t", host, got, want)
		}
	}
	if !(&ClientPolicy{}).SameHost("anything.example") {
		t.Error("a server that names no address refused a host")
	}
	if !(&ClientPolicy{Canonical: "http://localhost:80"}).SameHost("localhost") {
		t.Error("port 80 of http is its default")
	}
}

func TestUpdateSaysWhatToDo(t *testing.T) {
	p := &ClientPolicy{Min: "0.10.0", Pinned: "0.13.0", Canonical: "https://sourceful.myllra.io"}
	for _, c := range []struct {
		current *string
		host    string
		status  string
		urlOK   bool
		says    []string
	}{
		{optText("0.13.0"), "sourceful.myllra.io", api.ClientCurrent, true, []string{"0.13.0, the newest release"}},
		{optText("0.12.1"), "sourceful.myllra.io", api.ClientBehind, true, []string{"0.12.1", "0.13.0 is out", "`myllra update`"}},
		{optText("0.4.1"), "sourceful.myllra.io", api.ClientUnsupported, true, []string{"0.4.1, older than 0.10.0", "`myllra update` now"}},
		{nil, "sourceful.myllra.io", api.ClientUnknown, true, []string{"no myllra command line", "keep it at 0.13.0"}},
		{optText("0.13.0"), "myller.launch.sourceful.dev", api.ClientCurrent, false,
			[]string{"reaches Myllra at myller.launch.sourceful.dev", "address is https://sourceful.myllra.io",
				"https://sourceful.myllra.io/mcp", "MYLLRA_URL"}},
	} {
		u := p.Update(c.current, c.host)
		if u.Status != c.status || u.URLOK != c.urlOK || u.Latest != "0.13.0" || u.Min != "0.10.0" ||
			u.Command != "myllra update" || u.CanonicalURL == nil || *u.CanonicalURL != "https://sourceful.myllra.io" {
			t.Errorf("%s at %s: %+v", showText(c.current), c.host, u)
		}
		for _, s := range c.says {
			if !strings.Contains(u.Message, s) {
				t.Errorf("%s at %s: %q does not say %q", showText(c.current), c.host, u.Message, s)
			}
		}
		if NeedsNotice(u) != (c.status == api.ClientBehind || c.status == api.ClientUnsupported || !c.urlOK) {
			t.Errorf("%s at %s: NeedsNotice %t", showText(c.current), c.host, NeedsNotice(u))
		}
	}
}

// A session hears a notice once, and again only when there is something new to say.
func TestNoticeOncePerSessionAndRelease(t *testing.T) {
	p := &ClientPolicy{Pinned: "0.13.0", Canonical: "https://sourceful.myllra.io"}
	behind := p.Update(optText("0.12.0"), "sourceful.myllra.io")
	if !p.NoticeOnce(1, "a", behind) || p.NoticeOnce(1, "a", behind) {
		t.Fatal("not once")
	}
	if !p.NoticeOnce(1, "b", behind) || !p.NoticeOnce(2, "a", behind) {
		t.Fatal("another session or agent did not get it")
	}
	if p.NoticeOnce(1, "a", p.Update(optText("0.13.0"), "sourceful.myllra.io")) {
		t.Fatal("a current client got a notice")
	}
	p.Pinned = "0.14.0"
	if !p.NoticeOnce(1, "a", p.Update(optText("0.12.0"), "sourceful.myllra.io")) {
		t.Fatal("a new release gave no notice")
	}
	if !p.NoticeOnce(1, "a", p.Update(optText("0.12.0"), "myller.launch.sourceful.dev")) {
		t.Fatal("another address gave no notice")
	}
}

// The memory of notices stays bounded: past its size it starts over.
func TestNoticesStayBounded(t *testing.T) {
	p := &ClientPolicy{Pinned: "0.13.0"}
	behind := p.Update(optText("0.12.0"), "")
	for i := range noticedAbove + 5 {
		p.NoticeOnce(int64(i), "s", behind)
	}
	if n := len(p.noticed); n > noticedAbove {
		t.Fatalf("remembers %d sessions", n)
	}
}
