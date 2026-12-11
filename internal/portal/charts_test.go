package portal

import (
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
)

// wellFormed fails t unless markup is one well-formed element with no number gone wrong.
func wellFormed(t *testing.T, what, markup string) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(markup))
	depth, roots := 0, 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s is not well-formed: %v\n%s", what, err, markup)
		}
		switch tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
			}
			depth++
		case xml.EndElement:
			depth--
		}
	}
	if depth != 0 || roots != 1 {
		t.Errorf("%s: %d roots, depth %d", what, roots, depth)
	}
	for _, bad := range []string{"NaN", "Inf", "<script", "e+", "e-0"} {
		if strings.Contains(markup, bad) {
			t.Errorf("%s holds %q:\n%s", what, bad, markup)
		}
	}
}

func lastDays(n int) []time.Time {
	return core.DayStarts(time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC), n)
}

func TestCountsReadPlainly(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 1234567: "1,234,567", -1234: "-1,234"} {
		if got := count(n); got != want {
			t.Errorf("count(%d) = %q, want %q", n, got, want)
		}
	}
	for _, c := range []struct {
		v, top int64
		want   string
	}{{0, 8000, "0"}, {5000, 8000, "5,000"}, {0, 20000, "0"}, {12500, 20000, "12.5K"}, {20000, 20000, "20K"}, {1500000, 2000000, "1.5M"}} {
		if got := tickText(c.v, c.top); got != c.want {
			t.Errorf("tickText(%d, %d) = %q, want %q", c.v, c.top, got, c.want)
		}
	}
	if tenths(-0.01) != "0" || tenths(2.25) != "2.3" || tenths(10) != "10" {
		t.Error(tenths(-0.01), tenths(2.25), tenths(10))
	}
}

// An axis runs to a round number in about four round steps, never below 1.
func TestTheAxisIsRound(t *testing.T) {
	for _, c := range []struct{ most, top, step int64 }{
		{-1, 1, 1}, {0, 1, 1}, {1, 1, 1}, {3, 3, 1}, {4, 4, 1}, {5, 6, 2}, {7, 8, 2}, {9, 10, 5}, {21, 30, 10},
		{98, 100, 25}, {101, 150, 50}, {7000, 8000, 2000}, {123456, 150000, 50000},
	} {
		if top, step := scale(c.most); top != c.top || step != c.step {
			t.Errorf("scale(%d) = %d, %d, want %d, %d", c.most, top, step, c.top, c.step)
		}
	}
}

// A column chart has a column a day with its date and count in a title, the highest labelled,
// today's paler; a day with nothing has no column but keeps its title. Its summary says what it
// shows, escaped.
func TestColumnChart(t *testing.T) {
	if columnChart("x", messagesUnit, nil, nil, true, 180) != "" || columnChart("x", messagesUnit, lastDays(2), []int64{1}, true, 180) != "" {
		t.Error("a chart of no days, or of days without counts")
	}
	days := lastDays(30)
	counts := make([]int64, 30)
	counts[3], counts[10], counts[29] = 98, 98, 1
	svg := columnChart(`Messages <per> "day" & 'more'`, messagesUnit, days, counts, true, 180)
	wellFormed(t, "the columns", svg)
	for _, want := range []string{
		`role="img" aria-label="Messages &lt;per&gt; &quot;day&quot; &amp; &#39;more&#39;, 2026-11-11 Wed to 2026-12-10 Thu: 197 in all; ` +
			`the most, 98 messages, on 2026-11-21 Sat; 1 message today so far."`,
		`<title>2026-11-14 Sat: 98 messages</title>`, `<title>2026-12-10 Thu, today so far: 1 message</title>`,
		`<title>2026-11-12 Thu: 0 messages</title>`,
		`<text class="val" x="`, `>98</text>`, `>100</text>`, `>75</text>`, `>today</text>`, `>Dec 3</text>`, `>Nov 12</text>`,
		`<path class="bar now"`,
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("the columns lack %s", want)
		}
	}
	if n := strings.Count(svg, `<path class="bar`); n != 3 {
		t.Errorf("%d columns", n)
	}
	if n := strings.Count(svg, `<title>`); n != 30 {
		t.Errorf("%d titles", n)
	}
	// The value goes over the later of two highest columns only.
	if n := strings.Count(svg, `class="val"`); n != 1 {
		t.Errorf("%d values", n)
	}

	zero := columnChart("Messages per day", messagesUnit, days, make([]int64, 30), true, 180)
	wellFormed(t, "no messages", zero)
	if !strings.Contains(zero, `aria-label="Messages per day, 2026-11-11 Wed to 2026-12-10 Thu, today so far: none."`) ||
		strings.Contains(zero, `class="bar`) || strings.Contains(zero, `class="val"`) || !strings.Contains(zero, `>1</text>`) {
		t.Errorf("no messages:\n%s", zero)
	}

	one := columnChart("Messages per day", messagesUnit, days[29:], []int64{5}, true, 180)
	wellFormed(t, "one day", one)
	if strings.Count(one, `<path class="bar now"`) != 1 || !strings.Contains(one, `>today</text>`) ||
		!strings.Contains(one, `<title>2026-12-10 Thu, today so far: 5 messages</title>`) {
		t.Errorf("one day:\n%s", one)
	}
	// A column is never wider than 24 pixels, even alone.
	for _, d := range regexp.MustCompile(`<path class="bar now" d="M([0-9.]+) [0-9.]+V[0-9.]+Q[0-9.]+ [0-9.]+ [0-9.]+ [0-9.]+H[0-9.]+Q([0-9.]+) `).FindAllStringSubmatch(one, -1) {
		if d[1] != "472" || d[2] != "496" {
			t.Errorf("one day's column runs from %s to %s", d[1], d[2])
		}
	}
}

// A line chart draws a line and an end dot for each series, the last values where they lie
// apart, and a slot a day whose title holds every series' count.
func TestLineChart(t *testing.T) {
	days := lastDays(30)
	asked, done := make([]int64, 30), make([]int64, 30)
	asked[0], asked[29], done[29] = 4, 12, 1
	series := []daySeries{{Name: "Asked", Word: "asked", Class: "s1", Counts: asked}, {Name: "Done", Word: "<done>", Class: "s2", Counts: done}}
	svg := lineChart("Asks per day", days, series, 150)
	wellFormed(t, "the lines", svg)
	for _, want := range []string{
		`aria-label="Asks per day, 2026-11-11 Wed to 2026-12-10 Thu: 16 asked and 1 &lt;done&gt; in all; 12 asked and 1 &lt;done&gt; today so far."`,
		`<path class="line s1" d="M`, `<path class="line s2" d="M`, `<circle class="dot s1"`, `<circle class="dot s2"`,
		`<title>2026-11-11 Wed: 4 asked, 0 &lt;done&gt;</title>`, `<title>2026-12-10 Thu, today so far: 12 asked, 1 &lt;done&gt;</title>`,
		`>12</text>`, `<line class="xhair"`,
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("the lines lack %s", want)
		}
	}
	if n := strings.Count(svg, `class="val"`); n != 2 {
		t.Errorf("%d end values", n)
	}
	// Ends that meet get no values: the legend and the titles name them.
	done[29] = 12
	if svg := lineChart("Asks per day", days, series, 150); strings.Contains(svg, `class="val"`) {
		t.Errorf("ends that meet are labelled:\n%s", svg)
	}

	zero := lineChart("Asks per day", days, []daySeries{{Word: "asked", Class: "s1", Counts: make([]int64, 30)}}, 150)
	wellFormed(t, "no asks", zero)
	if !strings.Contains(zero, `: none."`) {
		t.Errorf("no asks:\n%s", zero)
	}
	one := lineChart("Asks per day", days[29:], []daySeries{{Word: "asked", Class: "s1", Counts: []int64{3}}}, 150)
	wellFormed(t, "one day", one)
	if strings.Count(one, `<circle`) != 1 || !strings.Contains(one, `<title>2026-12-10 Thu, today so far: 3 asked</title>`) {
		t.Errorf("one day:\n%s", one)
	}
	if lineChart("x", days, nil, 150) != "" || lineChart("x", days, []daySeries{{Counts: []int64{1}}}, 150) != "" {
		t.Error("a chart of no series, or of a series without a count a day")
	}
}

// The weekday and hour grid shades a cell by its share of the busiest, in five equal steps; its
// key names what each shade holds and leaves out a shade no count can take.
func TestHeatmap(t *testing.T) {
	var grid [7][24]int64
	empty := heatmap("Messages by hour", grid)
	wellFormed(t, "an empty grid", empty)
	if strings.Count(empty, `class="cell heat0"`) != 7*24 || !strings.Contains(empty, `aria-label="Messages by hour: none."`) {
		t.Errorf("an empty grid:\n%s", empty)
	}
	if keys := heatKeys(0); len(keys) != 1 || keys[0] != (legendKey{"heat0", "none"}) {
		t.Errorf("%v", keys)
	}

	grid[1][9], grid[1][10], grid[6][23], grid[0][0] = 10, 5, 1, 2
	svg := heatmap(`Messages <by> hour`, grid)
	wellFormed(t, "the grid", svg)
	for _, want := range []string{
		`aria-label="Messages &lt;by&gt; hour: 18 in all; the busiest hour, Tue 09:00 UTC, held 10 messages."`,
		`<rect class="cell heat5" x="`, `<title>Tue 09:00–10:00 UTC: 10 messages</title>`,
		`<title>Sun 23:00–24:00 UTC: 1 message</title>`, `>Mon</text>`, `>Sun</text>`, `>21</text>`, `>UTC</text>`,
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("the grid lacks %s", want)
		}
	}
	for n, level := range map[int64]int64{0: 0, 1: 1, 2: 1, 3: 2, 5: 3, 6: 3, 9: 5, 10: 5} {
		if got := heatLevel(n, 10); got != level {
			t.Errorf("heatLevel(%d, 10) = %d, want %d", n, got, level)
		}
	}
	keys := heatKeys(10)
	if len(keys) != 6 || keys[1] != (legendKey{"heat1", "1–2"}) || keys[5] != (legendKey{"heat5", "9–10"}) {
		t.Errorf("%v", keys)
	}
	// With a busiest cell of 2, a message alone is the third shade and two the fifth.
	if keys := heatKeys(2); len(keys) != 3 || keys[1] != (legendKey{"heat3", "1"}) || keys[2] != (legendKey{"heat5", "2"}) ||
		heatLevel(1, 2) != 3 || heatLevel(2, 2) != 5 {
		t.Errorf("%v", keys)
	}
}

// A sparkline names its channel and every day's count in its summary, escaped; a day with
// nothing has no column; today's is the accent.
func TestSparkline(t *testing.T) {
	days := lastDays(core.SparkDays)
	counts := make([]int64, core.SparkDays)
	counts[0], counts[13] = 2, 1000
	svg := sparkline(`x"><script>alert(1)</script>`, days, counts)
	wellFormed(t, "the sparkline", svg)
	for _, want := range []string{
		`aria-label="#x&quot;&gt;&lt;script&gt;alert(1)&lt;/script&gt;, messages a day from 2026-11-27 to today: 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1,000."`,
		`<title>2026-11-27 Fri: 2 messages</title>`, `<title>2026-12-10 Thu, today so far: 1,000 messages</title>`,
		`<path class="sbar now"`, `<line class="base"`,
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("the sparkline lacks %s", want)
		}
	}
	// A day of 2 beside one of 1,000 still shows.
	if strings.Count(svg, `<path class="sbar`) != 2 {
		t.Errorf("the sparkline:\n%s", svg)
	}
	zero := sparkline("general", days, make([]int64, core.SparkDays))
	wellFormed(t, "a quiet channel", zero)
	if strings.Contains(zero, `class="sbar`) || strings.Count(zero, "<title>") != core.SparkDays {
		t.Errorf("a quiet channel:\n%s", zero)
	}
	if sparkline("general", nil, nil) != "" || sparkline("general", days, []int64{1}) != "" {
		t.Error("a sparkline of no days, or of days without counts")
	}
}

func TestShare(t *testing.T) {
	for _, c := range []struct {
		n, most int64
		want    string
	}{{0, 0, "0"}, {3, 0, "0"}, {0, 5, "0"}, {5, 5, "1.0000"}, {1, 3, "0.3333"}, {9, 3, "1.0000"}} {
		if got := share(c.n, c.most); got != c.want {
			t.Errorf("share(%d, %d) = %q, want %q", c.n, c.most, got, c.want)
		}
	}
}
