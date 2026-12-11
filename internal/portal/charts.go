package portal

// The charts of the read-only pages, drawn here as inline SVG: the pages run no script (their
// policy allows none), so a chart is markup. Each is an image with a sentence that says what it
// shows (aria-label); each mark carries its numbers in a <title>, which a pointer shows; and the
// page puts the same numbers in a table beside it. Every text that goes in is escaped here, and
// the templates put the markup in as it is.
//
// The marks take classes, not colours: vizCSS in templates/shared.html gives the colours, with
// their dark values. One series wears the portal's accent, a second blue; the weekday and hour
// grid a ramp of the accent; text the page's own ink. The colours were checked for colour vision
// deficiency and contrast against the card, light and dark.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/htmlx"
)

// The day charts share their width and margins, so their days line up one above the other.
const (
	chartWidth  = 960
	chartLeft   = 48 // the counts on the axis
	chartRight  = 40 // the values at the lines' ends
	chartTop    = 20 // the value over the highest column
	chartBottom = 24 // the days
)

// unit names what a chart counts, one and many.
type unit struct{ one, many string }

func (u unit) of(n int64) string {
	if n == 1 {
		return "1 " + u.one
	}
	return count(n) + " " + u.many
}

var messagesUnit = unit{"message", "messages"}

// count writes a whole number with a comma between the thousands.
func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if n < 0 {
		sign, s = "-", s[1:]
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return sign + s
}

// tickText writes a count on an axis that reaches top: in full below 10,000, else short (12K).
func tickText(v, top int64) string {
	switch {
	case top < 10_000:
		return count(v)
	case v >= 1_000_000:
		return tenths(float64(v)/1e6) + "M"
	case v >= 1_000:
		return tenths(float64(v)/1e3) + "K"
	}
	return count(v)
}

// tenths writes f to a tenth, without a trailing .0.
func tenths(f float64) string {
	r := math.Round(f*10) / 10
	if r == 0 {
		r = 0 // no -0
	}
	return strconv.FormatFloat(r, 'f', -1, 64)
}

// scale is the top of a count axis and the step between its ticks: round numbers (1, 2, 2.5 or 5
// times a power of ten, whole), about four steps, and at least 1, so all zero still has an axis.
func scale(most int64) (top, step int64) {
	if most <= 0 {
		return 1, 1
	}
	for mag := int64(1); ; mag *= 10 {
		steps := []int64{mag, 2 * mag, 5 * mag}
		if mag >= 10 {
			steps = []int64{mag, 2 * mag, 25 * mag / 10, 5 * mag}
		}
		for _, s := range steps {
			if s*4 >= most {
				return (most + s - 1) / s * s, s
			}
		}
	}
}

// dayLabel names a day in a chart's titles and tables; the last is today, not over yet.
func dayLabel(day time.Time, today bool) string {
	s := day.UTC().Format("2006-01-02 Mon")
	if today {
		s += ", today so far"
	}
	return s
}

// dayPlot is where a chart's days go: a slot each, oldest left, over an axis from 0 to top.
type dayPlot struct {
	days      []time.Time
	height    float64
	top, step int64
}

func (p dayPlot) slot() float64 {
	return float64(chartWidth-chartLeft-chartRight) / float64(len(p.days))
}

// x is the middle of day i's slot.
func (p dayPlot) x(i int) float64 { return chartLeft + p.slot()*(float64(i)+0.5) }

func (p dayPlot) base() float64 { return p.height - chartBottom }

func (p dayPlot) y(v int64) float64 {
	return p.base() - float64(v)/float64(p.top)*(p.base()-chartTop)
}

// open starts the chart's markup, an image named by summary.
func (p dayPlot) open(b *strings.Builder, summary string) {
	fmt.Fprintf(b, `<svg class="viz-svg" viewBox="0 0 %d %s" width="%d" height="%s" role="img" aria-label="%s">`,
		chartWidth, tenths(p.height), chartWidth, tenths(p.height), htmlx.Escape(summary))
}

// axis draws the counts' gridlines and ticks, and every seventh day back from today.
func (p dayPlot) axis(b *strings.Builder) {
	for v := int64(0); v <= p.top; v += p.step {
		y := math.Round(p.y(v)) + 0.5
		class := "grid"
		if v == 0 {
			class = "base"
		}
		fmt.Fprintf(b, `<line class="%s" x1="%d" y1="%s" x2="%d" y2="%s"/>`, class, chartLeft, tenths(y), chartWidth-chartRight, tenths(y))
		fmt.Fprintf(b, `<text x="%d" y="%s" text-anchor="end">%s</text>`, chartLeft-8, tenths(y+4), tickText(v, p.top))
	}
	for i, day := range p.days {
		if (len(p.days)-1-i)%7 != 0 {
			continue
		}
		label := day.UTC().Format("Jan 2")
		if i == len(p.days)-1 {
			label = "today"
		}
		fmt.Fprintf(b, `<text x="%s" y="%s" text-anchor="middle">%s</text>`, tenths(p.x(i)), tenths(p.height-6), label)
	}
}

// hit is day i's slot over the whole plot, which a pointer finds and which shows title.
func (p dayPlot) hit(b *strings.Builder, i int, title string) {
	fmt.Fprintf(b, `<title>%s</title><rect class="hit" x="%s" y="%d" width="%s" height="%s"/>`, htmlx.Escape(title),
		tenths(p.x(i)-p.slot()/2), chartTop, tenths(p.slot()), tenths(p.base()-chartTop))
}

// columnPath is a column from the baseline at y+h up to y, its top corners rounded.
func columnPath(x, y, w, h float64) string {
	r := math.Min(4, math.Min(w/2, h))
	return fmt.Sprintf("M%s %sV%sQ%s %s %s %sH%sQ%s %s %s %sV%sZ",
		tenths(x), tenths(y+h), tenths(y+r), tenths(x), tenths(y), tenths(x+r), tenths(y),
		tenths(x+w-r), tenths(x+w), tenths(y), tenths(x+w), tenths(y+r), tenths(y+h))
}

// columnChart draws one count a day as columns, named label: the axis, each day's column with its
// date and count on hover, the highest labelled with its count, and today's, not over yet, paler.
// Its summary gives the sum of the days when they add up (not for, say, authors a day, as one
// author writes on many days). Nothing for no days.
func columnChart(label string, u unit, days []time.Time, counts []int64, addUp bool, height float64) string {
	if len(days) == 0 || len(days) != len(counts) {
		return ""
	}
	var total, most int64
	peak := -1
	for i, n := range counts {
		total += n
		if n > 0 && n >= most {
			most, peak = n, i
		}
	}
	p := dayPlot{days: days, height: height}
	p.top, p.step = scale(most)
	last := len(days) - 1
	summary := fmt.Sprintf("%s, %s to %s: none.", label, dayLabel(days[0], false), dayLabel(days[last], true))
	if peak >= 0 {
		sum := ""
		if addUp {
			sum = count(total) + " in all; "
		}
		summary = fmt.Sprintf("%s, %s to %s: %sthe most, %s, on %s; %s today so far.", label,
			dayLabel(days[0], false), dayLabel(days[last], false), sum, u.of(most), dayLabel(days[peak], false), u.of(counts[last]))
	}
	var b strings.Builder
	p.open(&b, summary)
	p.axis(&b)
	w := math.Min(24, p.slot()*0.7)
	for i, n := range counts {
		b.WriteString("<g>")
		p.hit(&b, i, dayLabel(days[i], i == last)+": "+u.of(n))
		if n > 0 {
			class := "bar"
			if i == last {
				class = "bar now"
			}
			y := math.Min(p.y(n), p.base()-1.5)
			fmt.Fprintf(&b, `<path class="%s" d="%s"/>`, class, columnPath(p.x(i)-w/2, y, w, p.base()-y))
		}
		b.WriteString("</g>")
	}
	if peak >= 0 {
		fmt.Fprintf(&b, `<text class="val" x="%s" y="%s" text-anchor="middle">%s</text>`, tenths(p.x(peak)), tenths(p.y(most)-6), count(most))
	}
	b.WriteString("</svg>")
	return b.String()
}

// daySeries is one line of a line chart: its name, the word its counts take in a title ("3
// asked"), its class (s1, s2: the colour), and a count a day.
type daySeries struct {
	Name, Word, Class string
	Counts            []int64
}

// lineChart draws a few counts a day as lines on one axis, named label: each line ends in a dot
// and, where the ends lie apart, its last value; a day's slot shows every line's count on hover,
// with a hairline across. The legend is the page's, from the series' names. Nothing for no days.
func lineChart(label string, days []time.Time, series []daySeries, height float64) string {
	if len(days) == 0 || len(series) == 0 {
		return ""
	}
	for _, s := range series {
		if len(s.Counts) != len(days) {
			return ""
		}
	}
	var most int64
	totals := make([]string, len(series))
	todays := make([]string, len(series))
	last := len(days) - 1
	for k, s := range series {
		var total int64
		for _, n := range s.Counts {
			total += n
			most = max(most, n)
		}
		totals[k] = count(total) + " " + s.Word
		todays[k] = count(s.Counts[last]) + " " + s.Word
	}
	p := dayPlot{days: days, height: height}
	p.top, p.step = scale(most)
	summary := fmt.Sprintf("%s, %s to %s: none.", label, dayLabel(days[0], false), dayLabel(days[last], true))
	if most > 0 {
		summary = fmt.Sprintf("%s, %s to %s: %s in all; %s today so far.", label, dayLabel(days[0], false),
			dayLabel(days[last], false), strings.Join(totals, " and "), strings.Join(todays, " and "))
	}
	var b strings.Builder
	p.open(&b, summary)
	p.axis(&b)
	ends := make([]float64, len(series))
	for k, s := range series {
		var d strings.Builder
		for i, n := range s.Counts {
			if i == 0 {
				d.WriteString("M")
			} else {
				d.WriteString("L")
			}
			fmt.Fprintf(&d, "%s %s", tenths(p.x(i)), tenths(p.y(n)))
		}
		fmt.Fprintf(&b, `<path class="line %s" d="%s"/>`, s.Class, d.String())
		ends[k] = p.y(s.Counts[last])
	}
	for k, s := range series {
		fmt.Fprintf(&b, `<circle class="dot %s" cx="%s" cy="%s" r="4"/>`, s.Class, tenths(p.x(last)), tenths(ends[k]))
	}
	apart := true
	for k := range ends {
		for j := k + 1; j < len(ends); j++ {
			apart = apart && math.Abs(ends[k]-ends[j]) >= 14
		}
	}
	if apart {
		for k, s := range series {
			fmt.Fprintf(&b, `<text class="val" x="%s" y="%s">%s</text>`, tenths(p.x(last)+10), tenths(ends[k]+4), count(s.Counts[last]))
		}
	}
	for i := range days {
		parts := make([]string, len(series))
		for k, s := range series {
			parts[k] = count(s.Counts[i]) + " " + s.Word
		}
		b.WriteString("<g>")
		p.hit(&b, i, dayLabel(days[i], i == last)+": "+strings.Join(parts, ", "))
		fmt.Fprintf(&b, `<line class="xhair" x1="%s" y1="%d" x2="%s" y2="%s"/>`, tenths(p.x(i)), chartTop, tenths(p.x(i)), tenths(p.base()))
		b.WriteString("</g>")
	}
	b.WriteString("</svg>")
	return b.String()
}

// legendKey is a line of a chart's legend: the class of its swatch, and its text.
type legendKey struct {
	Class, Text string
}

var weekdays = [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// heatLevels is how many shades the weekday and hour grid has besides none.
const heatLevels = 5

// heatLevel is the shade of a cell that holds n of at most most: 0 for none, else 1 to
// heatLevels, each an equal share of the range.
func heatLevel(n, most int64) int64 {
	if n <= 0 || most <= 0 {
		return 0
	}
	return (n*heatLevels + most - 1) / most
}

// heatKeys is the legend of the shades: what each holds, from none up, leaving out a shade no
// count can take.
func heatKeys(most int64) []legendKey {
	keys := []legendKey{{"heat0", "none"}}
	for k := int64(1); k <= heatLevels && most > 0; k++ {
		lo, hi := (k-1)*most/heatLevels+1, k*most/heatLevels
		switch {
		case lo > hi:
			continue
		case lo == hi:
			keys = append(keys, legendKey{"heat" + strconv.FormatInt(k, 10), count(lo)})
		default:
			keys = append(keys, legendKey{"heat" + strconv.FormatInt(k, 10), count(lo) + "–" + count(hi)})
		}
	}
	return keys
}

// heatmap draws messages by weekday (Monday on top) and hour of the day as a grid of cells, a
// darker shade (in the dark, a brighter one) for more, each cell's count on hover; label says
// over what time. Its legend is heatKeys.
func heatmap(label string, grid [7][24]int64) string {
	const left, top, cellH = 40.0, 18.0, 24.0
	cellW := (chartWidth - left) / 24
	height := top + 7*cellH + 2
	var most, total int64
	busiest := [2]int{-1, -1}
	for d, row := range grid {
		for h, n := range row {
			total += n
			if n > most {
				most, busiest = n, [2]int{d, h}
			}
		}
	}
	summary := label + ": none."
	if most > 0 {
		summary = fmt.Sprintf("%s: %s in all; the busiest hour, %s %02d:00 UTC, held %s.", label, count(total),
			weekdays[busiest[0]], busiest[1], messagesUnit.of(most))
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="viz-svg" viewBox="0 0 %d %s" width="%d" height="%s" role="img" aria-label="%s">`,
		chartWidth, tenths(height), chartWidth, tenths(height), htmlx.Escape(summary))
	fmt.Fprintf(&b, `<text x="%s" y="12" text-anchor="end">UTC</text>`, tenths(left-8))
	for h := 0; h < 24; h += 3 {
		fmt.Fprintf(&b, `<text x="%s" y="12" text-anchor="middle">%02d</text>`, tenths(left+cellW*(float64(h)+0.5)), h)
	}
	for d, row := range grid {
		y := top + cellH*float64(d)
		fmt.Fprintf(&b, `<text x="%s" y="%s" text-anchor="end">%s</text>`, tenths(left-8), tenths(y+cellH/2+3), weekdays[d])
		for h, n := range row {
			title := fmt.Sprintf("%s %02d:00–%02d:00 UTC: %s", weekdays[d], h, h+1, messagesUnit.of(n))
			fmt.Fprintf(&b, `<rect class="cell heat%d" x="%s" y="%s" width="%s" height="%s" rx="3"><title>%s</title></rect>`,
				heatLevel(n, most), tenths(left+cellW*float64(h)+1), tenths(y+1), tenths(cellW-2), tenths(cellH-2), htmlx.Escape(title))
		}
	}
	b.WriteString("</svg>")
	return b.String()
}

// sparkline draws a channel's messages a day as small columns on its own scale, today's in the
// accent and the rest quiet, each day's count on hover. Nothing for no days.
func sparkline(channel string, days []time.Time, counts []int64) string {
	if len(days) == 0 || len(days) != len(counts) {
		return ""
	}
	const barW, gap, height = 5.0, 2.0, 22.0
	base := height - 2
	width := float64(len(counts))*(barW+gap) - gap
	var most int64
	texts := make([]string, len(counts))
	for i, n := range counts {
		most = max(most, n)
		texts[i] = count(n)
	}
	last := len(days) - 1
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" viewBox="0 0 %s %s" width="%s" height="%s" role="img" aria-label="%s">`,
		tenths(width), tenths(height), tenths(width), tenths(height),
		htmlx.Escape(fmt.Sprintf("#%s, messages a day from %s to today: %s.", channel, days[0].UTC().Format("2006-01-02"), strings.Join(texts, ", "))))
	fmt.Fprintf(&b, `<line class="base" x1="0" y1="%s" x2="%s" y2="%s"/>`, tenths(base+0.5), tenths(width), tenths(base+0.5))
	for i, n := range counts {
		x := float64(i) * (barW + gap)
		fmt.Fprintf(&b, `<g><title>%s</title><rect class="hit" x="%s" y="0" width="%s" height="%s"/>`,
			htmlx.Escape(dayLabel(days[i], i == last)+": "+messagesUnit.of(n)), tenths(x-gap/2), tenths(barW+gap), tenths(height))
		if n > 0 {
			h := math.Max(1.5, float64(n)/float64(most)*(base-1))
			class := "sbar"
			if i == last {
				class = "sbar now"
			}
			fmt.Fprintf(&b, `<path class="%s" d="%s"/>`, class, columnPath(x, base-h, barW, h))
		}
		b.WriteString("</g>")
	}
	b.WriteString("</svg>")
	return b.String()
}

// share is n's part of most, for the width of a bar: a number from 0 to 1, to four places.
func share(n, most int64) string {
	if most <= 0 || n <= 0 {
		return "0"
	}
	return strconv.FormatFloat(math.Min(1, float64(n)/float64(most)), 'f', 4, 64)
}
