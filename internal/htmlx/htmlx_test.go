package htmlx

import "testing"

func TestEscape(t *testing.T) {
	if got := Escape(`<a href="x">Tom & Jerry's</a>`); got != "&lt;a href=&quot;x&quot;&gt;Tom &amp; Jerry&#39;s&lt;/a&gt;" {
		t.Fatal(got)
	}
}
