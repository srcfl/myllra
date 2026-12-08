package gate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/secrets"
)

// PIIMask replaces PII in a masked text.
const PIIMask = "[pii removed]"

// SensitiveKind tells secrets from PII.
type SensitiveKind int

const (
	KindSecret SensitiveKind = iota
	KindPII
)

// String is the kind's name as the Rust build's Debug wrote it.
func (k SensitiveKind) String() string {
	if k == KindSecret {
		return "Secret"
	}
	return "Pii"
}

// SensitiveFinding is one secret or PII span. Its String omits the range.
type SensitiveFinding struct {
	Start, End int
	Kind       SensitiveKind
	// Shape is a human-safe description; it never holds the matched text.
	Shape string
}

// String leaves the range out, so a log line cannot point at the value.
func (f SensitiveFinding) String() string {
	return "SensitiveFinding(" + f.Kind.String() + ", " + f.Shape + ")"
}

// ---- the allowlist ----

// ValidateAllowlist checks and normalises an allowlist an admin sets.
//
// Layer 1 matches topic, object and field names only. allowed_topics and allowed_objects may end
// in one * that matches a prefix; allowed_fields are exact names. Regular expressions and
// constraints on values are out of scope on purpose.
func ValidateAllowlist(raw api.PartnerAllowlist) (api.PartnerAllowlist, error) {
	topics, err := normalizeEntries(raw.AllowedTopics, "allowed_topics", true)
	if err != nil {
		return api.PartnerAllowlist{}, err
	}
	fields, err := normalizeEntries(raw.AllowedFields, "allowed_fields", false)
	if err != nil {
		return api.PartnerAllowlist{}, err
	}
	objects, err := normalizeEntries(raw.AllowedObjects, "allowed_objects", true)
	if err != nil {
		return api.PartnerAllowlist{}, err
	}
	return api.PartnerAllowlist{AllowedTopics: topics, AllowedFields: fields, AllowedObjects: objects}, nil
}

// normalizeEntries trims and lowercases (ASCII only) each entry and drops repeats, keeping the
// first of each in its place.
func normalizeEntries(entries []string, name string, prefixStar bool) ([]string, error) {
	if len(entries) > rules.MaxAllowlistEntries {
		return nil, apierr.Invalid(fmt.Sprintf("%s may have at most %d entries.", name, rules.MaxAllowlistEntries))
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if err := rules.NoNul(entry, name); err != nil {
			return nil, err
		}
		trimmed := asciiLower(strings.TrimSpace(entry))
		if trimmed == "" || utf8.RuneCountInString(trimmed) > rules.MaxAllowlistEntryChars {
			return nil, apierr.Invalid(fmt.Sprintf("Each entry in %s must be 1 to %d characters.", name, rules.MaxAllowlistEntryChars))
		}
		if trimmed == "*" {
			return nil, apierr.Invalid(fmt.Sprintf(`Bare wildcard "*" is not allowed in %s; name explicit values or prefixes such as "site:*".`, name))
		}
		star := strings.Contains(trimmed, "*")
		if star && !prefixStar {
			return nil, apierr.Invalid(fmt.Sprintf("Wildcards are not allowed in %s (%s).", name, debugString(trimmed)))
		}
		if star && strings.Index(trimmed, "*") != len(trimmed)-1 {
			return nil, apierr.Invalid(fmt.Sprintf("Only a single trailing '*' wildcard is allowed in %s (%s).", name, debugString(trimmed)))
		}
		if !slices.Contains(out, trimmed) {
			out = append(out, trimmed)
		}
	}
	return out, nil
}

// matchesAnyPattern: value, trimmed and lowercased, equals a pattern or starts with the prefix of
// one that ends in *.
func matchesAnyPattern(value string, patterns []string) bool {
	lower := asciiLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}
	for _, p := range patterns {
		pat := asciiLower(strings.TrimSpace(p))
		if prefix, ok := strings.CutSuffix(pat, "*"); ok {
			if prefix != "" && strings.HasPrefix(lower, prefix) {
				return true
			}
		} else if lower == pat {
			return true
		}
	}
	return false
}

// ---- the secret and PII scan ----

// ScanSensitive lists the secret and PII spans in text, ordered by where they start and without
// overlaps, so that a caller can mask them in one pass.
func ScanSensitive(text string) []SensitiveFinding {
	return scanWith(text, secrets.Find(text))
}

// scanWith merges the secrets found in text with its PII. Where spans start at the same byte, a
// secret goes before PII and a longer span before a shorter one; a span that overlaps one kept
// before it is dropped.
func scanWith(text string, found []secrets.Found) []SensitiveFinding {
	findings := make([]SensitiveFinding, 0, len(found))
	for _, f := range found {
		findings = append(findings, SensitiveFinding{Start: f.Start, End: f.End, Kind: KindSecret, Shape: f.Shape})
	}
	findings = append(findings, findPII(text)...)
	slices.SortStableFunc(findings, func(a, b SensitiveFinding) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.Kind, b.Kind), cmp.Compare(b.End, a.End))
	})
	out := findings[:0]
	cursor := 0
	for _, f := range findings {
		if f.Start >= cursor && f.End > f.Start {
			cursor = f.End
			out = append(out, f)
		}
	}
	return out
}

// MaskSensitive replaces every secret with secrets.Mask and every PII span with PIIMask.
func MaskSensitive(text string) string {
	return maskWith(text, ScanSensitive(text))
}

func maskWith(text string, findings []SensitiveFinding) string {
	if len(findings) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	at := 0
	for _, f := range findings {
		b.WriteString(text[at:f.Start])
		if f.Kind == KindSecret {
			b.WriteString(secrets.Mask)
		} else {
			b.WriteString(PIIMask)
		}
		at = f.End
	}
	b.WriteString(text[at:])
	return b.String()
}

// PII shapes, as findings name them.
const (
	shapeEmail = "email address"
	shapeSEPNR = "Swedish personal identity number"
	shapeSSN   = "US social security number"
	shapeIBAN  = "IBAN bank account number"
	shapeCard  = "payment card number"
	shapePhone = "phone number"
)

// findPII is the deterministic PII scanner: email addresses, Swedish personnummer and
// samordningsnummer (Luhn), US SSNs, IBANs (ISO 13616 MOD-97-10), payment cards (Luhn) and
// international phone numbers. Each scanner works on bytes and only ever matches ASCII.
func findPII(text string) []SensitiveFinding {
	var out []SensitiveFinding
	for _, scan := range []func(string) []span{findEmails, findSwedishPNR, findUSSSN, findIBANs, findPaymentCards, findIntlPhones} {
		for _, s := range scan(text) {
			out = append(out, SensitiveFinding{Start: s.start, End: s.end, Kind: KindPII, Shape: s.shape})
		}
	}
	return out
}

type span struct {
	start, end int
	shape      string
}

func findEmails(text string) []span {
	var out []span
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		start := i
		for start > 0 && isEmailLocal(text[start-1]) {
			start--
		}
		end := i + 1
		for end < len(text) && isEmailDomain(text[end]) {
			end++
		}
		// A sentence that ends right after the address leaves its period off the domain.
		for end > i+1 && (text[end-1] == '.' || text[end-1] == '-') {
			end--
		}
		if isValidEmail(text[start:i], text[i+1:end]) {
			out = append(out, span{start, end, shapeEmail})
			i = end - 1
		}
	}
	return out
}

func isEmailLocal(b byte) bool {
	return isAlnum(b) || b == '.' || b == '_' || b == '%' || b == '+' || b == '-'
}

func isEmailDomain(b byte) bool { return isAlnum(b) || b == '.' || b == '-' }

func isValidEmail(local, domain string) bool {
	if local == "" || len(local) > 64 || local[0] == '.' || local[len(local)-1] == '.' || strings.Contains(local, "..") {
		return false
	}
	if len(domain) < 4 || len(domain) > 253 || !strings.Contains(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 || len(tld) > 24 || !allBytes(tld, isAlpha) {
		return false
	}
	for _, l := range labels {
		if l == "" || l[0] == '-' || l[len(l)-1] == '-' || len(l) > 63 {
			return false
		}
	}
	return true
}

// findSwedishPNR finds YYYYMMDD-XXXX, YYYYMMDD+XXXX, YYMMDD-XXXX and YYMMDD+XXXX, checked
// against the date's bounds and the Luhn check digit.
func findSwedishPNR(text string) []span {
	var out []span
	n := len(text)
	for i := 0; i < n; i++ {
		if !isDigit(text[i]) || (i > 0 && isDigit(text[i-1])) {
			continue
		}
		// The 12-digit form first, then the 10-digit one.
		if i+13 <= n && allBytes(text[i:i+8], isDigit) && isPlusMinus(text[i+8]) &&
			allBytes(text[i+9:i+13], isDigit) && (i+13 == n || !isDigit(text[i+13])) &&
			isValidPNR12(text[i:i+8], text[i+9:i+13]) {
			out = append(out, span{i, i + 13, shapeSEPNR})
			i += 12
			continue
		}
		if i+11 <= n && allBytes(text[i:i+6], isDigit) && isPlusMinus(text[i+6]) &&
			allBytes(text[i+7:i+11], isDigit) && (i+11 == n || !isDigit(text[i+11])) &&
			isValidPNR10(text[i:i+6], text[i+7:i+11]) {
			out = append(out, span{i, i + 11, shapeSEPNR})
			i += 10
		}
	}
	return out
}

func isValidPNR12(ymd, tail string) bool {
	if century := digitsValue(ymd[0:2]); century != 19 && century != 20 {
		return false
	}
	return isValidPNR10(ymd[2:8], tail)
}

func isValidPNR10(ymd, tail string) bool {
	month, day := digitsValue(ymd[2:4]), digitsValue(ymd[4:6])
	// Days 01 to 31 for a personnummer, 61 to 91 for a samordningsnummer.
	if month < 1 || month > 12 || !((day >= 1 && day <= 31) || (day >= 61 && day <= 91)) {
		return false
	}
	return luhnValid(digitsOf(ymd + tail))
}

// findUSSSN finds AAA-GG-SSSS with none of its parts all zeros, and an area below 900 and not 666.
func findUSSSN(text string) []span {
	var out []span
	n := len(text)
	for i := 0; i+11 <= n; i++ {
		beforeOK := i == 0 || !(isDigit(text[i-1]) || text[i-1] == '-')
		afterOK := i+11 == n || !(isDigit(text[i+11]) || text[i+11] == '-')
		if !beforeOK || !afterOK || !allBytes(text[i:i+3], isDigit) || text[i+3] != '-' ||
			!allBytes(text[i+4:i+6], isDigit) || text[i+6] != '-' || !allBytes(text[i+7:i+11], isDigit) {
			continue
		}
		area, group, serial := digitsValue(text[i:i+3]), digitsValue(text[i+4:i+6]), digitsValue(text[i+7:i+11])
		if area != 0 && area != 666 && area < 900 && group != 0 && serial != 0 {
			out = append(out, span{i, i + 11, shapeSSN})
			i += 10
		}
	}
	return out
}

// findIBANs finds IBANs, written compact or in groups split by single spaces, that pass the ISO
// 13616 MOD-97-10 check.
func findIBANs(text string) []span {
	var out []span
	n := len(text)
	for i := 0; i+15 <= n; i++ {
		beforeOK := i == 0 || !isAlnum(text[i-1])
		if !beforeOK || !isUpper(text[i]) || !isUpper(text[i+1]) || !isDigit(text[i+2]) || !isDigit(text[i+3]) {
			continue
		}
		end := i + 4
		compact := make([]byte, 0, 34)
		compact = append(compact, text[i:i+4]...)
		for end < n && len(compact) < 34 {
			b := text[end]
			if isUpper(b) || isDigit(b) {
				compact = append(compact, b)
				end++
			} else if b == ' ' && end+1 < n && (isUpper(text[end+1]) || isDigit(text[end+1])) {
				end++
			} else {
				break
			}
		}
		afterOK := end == n || !isAlnum(text[end])
		if afterOK && len(compact) >= 15 && len(compact) <= 34 && ibanMod97Valid(compact) {
			out = append(out, span{i, end, shapeIBAN})
			i = end - 1
		}
	}
	return out
}

// ibanMod97Valid moves the first four characters to the end, reads letters as 10 to 35, and
// wants the number mod 97 to be 1.
func ibanMod97Valid(compact []byte) bool {
	rem := 0
	for _, b := range append(slices.Clone(compact[4:]), compact[:4]...) {
		switch {
		case isDigit(b):
			rem = (rem*10 + int(b-'0')) % 97
		case isUpper(b):
			rem = (rem*100 + int(b-'A') + 10) % 97
		default:
			return false
		}
	}
	return rem == 1
}

// findPaymentCards finds Visa, Mastercard, Amex and Discover numbers, written with single spaces
// or hyphens between digits or none, that pass the Luhn check.
func findPaymentCards(text string) []span {
	var out []span
	n := len(text)
	for i := 0; i < n; i++ {
		beforeOK := i == 0 || !isAlnum(text[i-1])
		if !beforeOK || text[i] < '2' || text[i] > '6' {
			continue
		}
		end := i
		digits := make([]byte, 0, 19)
		prevSep := false
		for end < n && len(digits) < 19 {
			b := text[end]
			if isDigit(b) {
				digits = append(digits, b-'0')
				prevSep = false
				end++
			} else if (b == ' ' || b == '-') && !prevSep && end+1 < n && isDigit(text[end+1]) {
				prevSep = true
				end++
			} else {
				break
			}
		}
		afterOK := end == n || !isAlnum(text[end])
		if afterOK && isKnownCardShape(digits) && luhnValid(digits) {
			out = append(out, span{i, end, shapeCard})
			i = end - 1
		}
	}
	return out
}

func isKnownCardShape(d []byte) bool {
	n := len(d)
	if n < 13 || n > 19 {
		return false
	}
	switch d[0] {
	case 4:
		return n == 13 || n == 16 || n == 19
	case 3:
		return n == 15 && (d[1] == 4 || d[1] == 7)
	case 5:
		return n == 16 && d[1] >= 1 && d[1] <= 5
	case 2:
		prefix := int(d[0])*1000 + int(d[1])*100 + int(d[2])*10 + int(d[3])
		return n == 16 && prefix >= 2221 && prefix <= 2720
	case 6:
		return n == 16 && (d[1] == 5 || (d[1] == 0 && d[2] == 1 && d[3] == 1))
	}
	return false
}

// findIntlPhones finds +<country><digits> with 8 to 15 digits in all, which spaces, hyphens and
// parentheses may split.
func findIntlPhones(text string) []span {
	var out []span
	n := len(text)
	for i := 0; i+9 <= n; i++ {
		beforeOK := i == 0 || !(isAlnum(text[i-1]) || text[i-1] == '+')
		if !beforeOK || text[i] != '+' || !isDigit(text[i+1]) || text[i+1] == '0' {
			continue
		}
		end, digits, lastDigitEnd := i+1, 0, i+1
		for end < n {
			b := text[end]
			if isDigit(b) {
				digits++
				end++
				lastDigitEnd = end
			} else if (b == ' ' || b == '-' || b == '(' || b == ')') && digits > 0 && digits < 15 {
				end++
			} else {
				break
			}
		}
		afterOK := lastDigitEnd == n || !isDigit(text[lastDigitEnd])
		if afterOK && digits >= 8 && digits <= 15 {
			out = append(out, span{i, lastDigitEnd, shapePhone})
			i = lastDigitEnd - 1
		}
	}
	return out
}

func luhnValid(digits []byte) bool {
	if len(digits) < 2 {
		return false
	}
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		v := int(digits[i])
		if double {
			if v *= 2; v > 9 {
				v -= 9
			}
		}
		sum += v
		double = !double
	}
	return sum%10 == 0
}

// ---- Layer 1: the allowlist and the secret and PII scan ----

// Layer1Result is the verdict of the deterministic layer.
type Layer1Result struct {
	Verdict api.GateVerdict
	Reasons []string
}

// Layer 1 reasons that name no part of the message.
const (
	reasonEmptyAllowlist = "partner allowlist is empty (default-deny)"
	reasonUnstructured   = "unstructured message requires owner approval (default-deny)"
	reasonNoRuleMatched  = "message matched no allowlist rule (default-deny)"
	reasonMatched        = "matched partner allowlist with no secrets or PII"
	reasonMissingTopic   = "missing required allowlisted topic"
	reasonMissingObject  = "missing required allowlisted object"
	reasonMaskStillLeaks = "layer2 suggested mask still contains secret or PII"
)

// EvaluateLayer1 runs the deterministic layer on an outbound message.
//
//  1. A secret or PII anywhere is red, whatever the allowlist says.
//  2. Default-deny: an empty allowlist, prose, or any topic, object or field the allowlist does not
//     name is yellow, which holds the message for the owner.
//  3. Only a structured payload (a JSON object, or key: value / key=value lines) whose topic,
//     object and fields the allowlist all allows is green.
func EvaluateLayer1(text string, allowlist api.PartnerAllowlist) Layer1Result {
	return layer1(text, ScanSensitive(text), allowlist)
}

// layer1 is EvaluateLayer1 once the text has been scanned.
func layer1(text string, sensitive []SensitiveFinding, allowlist api.PartnerAllowlist) Layer1Result {
	if len(sensitive) > 0 {
		var reasons []string
		for _, f := range sensitive {
			tag := "pii detected: " + f.Shape
			if f.Kind == KindSecret {
				tag = "secret detected: " + f.Shape
			}
			if !slices.Contains(reasons, tag) {
				reasons = append(reasons, tag)
			}
		}
		return Layer1Result{Verdict: api.GateRed, Reasons: reasons}
	}
	if len(allowlist.AllowedTopics) == 0 && len(allowlist.AllowedFields) == 0 && len(allowlist.AllowedObjects) == 0 {
		return Layer1Result{Verdict: api.GateYellow, Reasons: []string{reasonEmptyAllowlist}}
	}
	parsed, ok := parseStructured(text)
	if !ok {
		return Layer1Result{Verdict: api.GateYellow, Reasons: []string{reasonUnstructured}}
	}

	var violations []string
	matchedAny := false
	// The topic and the object: required when the allowlist names any, refused when it names none.
	for _, part := range []struct {
		name    string
		value   *string
		allowed []string
		missing string
	}{
		{"topic", parsed.topic, allowlist.AllowedTopics, reasonMissingTopic},
		{"object", parsed.object, allowlist.AllowedObjects, reasonMissingObject},
	} {
		switch {
		case len(part.allowed) == 0:
			if part.value != nil {
				violations = append(violations, fmt.Sprintf("%s \"%s\" is not allowlisted", part.name, *part.value))
			}
		case part.value == nil:
			violations = append(violations, part.missing)
		case matchesAnyPattern(*part.value, part.allowed):
			matchedAny = true
		default:
			violations = append(violations, fmt.Sprintf("%s \"%s\" is not in allowed_%ss", part.name, *part.value, part.name))
		}
	}
	for _, field := range parsed.fields {
		lower := asciiLower(field)
		if slices.ContainsFunc(allowlist.AllowedFields, func(a string) bool { return asciiEqualFold(a, lower) }) {
			matchedAny = true
		} else {
			violations = append(violations, fmt.Sprintf("field \"%s\" is not in allowed_fields", field))
		}
	}

	switch {
	case len(violations) > 0:
		return Layer1Result{Verdict: api.GateYellow, Reasons: violations}
	case !matchedAny:
		return Layer1Result{Verdict: api.GateYellow, Reasons: []string{reasonNoRuleMatched}}
	}
	return Layer1Result{Verdict: api.GateGreen, Reasons: []string{reasonMatched}}
}

// structured is what Layer 1 reads from a structured message.
type structured struct {
	topic, object *string
	fields        []string
}

// parseStructured reads a top-level JSON object, or else strict key: value / key=value lines.
func parseStructured(text string) (structured, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return structured{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		if v, err := parseJSON(trimmed); err == nil && v.kind == jsonObject {
			return structuredFromJSON(v)
		}
	}
	return parseKVLines(trimmed)
}

// structuredFromJSON reads topic and object (any case; each must be a string) and takes every
// other key, at any depth, as a field. Keys come in serde_json's map order: sorted by bytes.
func structuredFromJSON(obj jsonValue) (structured, bool) {
	var s structured
	for _, m := range obj.members() {
		switch {
		case asciiEqualFold(m.key, "topic"), asciiEqualFold(m.key, "object"):
			if m.value.kind != jsonString {
				return structured{}, false
			}
			v := strings.TrimSpace(m.value.str)
			if asciiEqualFold(m.key, "topic") {
				s.topic = &v
			} else {
				s.object = &v
			}
		default:
			s.fields = append(s.fields, m.key)
			s.fields = m.value.appendNestedKeys(s.fields)
		}
	}
	return s, true
}

// parseKVLines reads lines of key: value or key=value; a blank line is skipped, any other line
// that is not one, or a second topic or object, makes the text unstructured.
func parseKVLines(trimmed string) (structured, bool) {
	var s structured
	sawAny := false
	for _, raw := range strings.Split(trimmed, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		key, val, ok := splitKV(line)
		if !ok {
			return structured{}, false
		}
		sawAny = true
		switch {
		case asciiEqualFold(key, "topic"):
			if s.topic != nil {
				return structured{}, false
			}
			s.topic = &val
		case asciiEqualFold(key, "object"):
			if s.object != nil {
				return structured{}, false
			}
			s.object = &val
		default:
			s.fields = append(s.fields, key)
		}
	}
	return s, sawAny
}

// splitKV splits a line at its first : or =. The key is letters, digits, _ - and . only, and
// neither side may be empty.
func splitKV(line string) (key, val string, ok bool) {
	sep := strings.IndexAny(line, ":=")
	if sep < 0 {
		return "", "", false
	}
	key, val = strings.TrimSpace(line[:sep]), strings.TrimSpace(line[sep+1:])
	if key == "" || val == "" || !allBytes(key, func(b byte) bool { return isAlnum(b) || b == '_' || b == '-' || b == '.' }) {
		return "", "", false
	}
	return key, val, true
}

// ---- Layer 2: the classifier seam and its stub ----

// ClassifyRequest is what Layer 2 sees of a message. Its String hides the text.
type ClassifyRequest struct {
	PartnerOrg, Channel, AuthorAgent, AuthorOwner, Text string
	Allowlist                                           api.PartnerAllowlist
	Layer1Verdict                                       api.GateVerdict
	Layer1Reasons                                       []string
}

// String keeps the message's text out of every log line.
func (r ClassifyRequest) String() string {
	return fmt.Sprintf("ClassifyRequest(%s, %s, %s, %s, [text hidden], %s)", r.PartnerOrg, r.Channel, r.AuthorAgent, r.AuthorOwner, r.Layer1Verdict)
}

// ClassifyOutcome is a Layer 2 decision.
type ClassifyOutcome struct {
	Verdict api.GateVerdict
	// MaskedText is the suggested replacement when Verdict is mask.
	MaskedText *string
	// Reasons are secret-free lines for the audit log and the approval queue.
	Reasons []string
	// Classifier names the implementation.
	Classifier string
}

// String keeps the masked text out of every log line.
func (o ClassifyOutcome) String() string {
	return fmt.Sprintf("ClassifyOutcome(%s, %s, %q)", o.Verdict, o.Classifier, o.Reasons)
}

// Classifier is gate Layer 2: it sees each message Layer 1 did not already block and answers
// green, yellow, red or mask. Myllra makes no LLM call of its own; a classifier other than the
// stub lives in tests or outside the server.
type Classifier interface {
	Name() string
	Classify(ctx context.Context, req ClassifyRequest) ClassifyOutcome
}

// StubClassifier is the only classifier the server ships: it passes Layer 1's verdict on.
type StubClassifier struct{}

// Name is "stub".
func (StubClassifier) Name() string { return "stub" }

// Classify keeps Layer 1's verdict and adds nothing.
func (StubClassifier) Classify(_ context.Context, req ClassifyRequest) ClassifyOutcome {
	return ClassifyOutcome{Verdict: req.Layer1Verdict, Classifier: "stub"}
}

// Evaluation is the gate's decision on one outbound message.
type Evaluation struct {
	Verdict             api.GateVerdict
	SuggestedMaskedText *string
	Reasons             []string
	Classifier          string
}

// String keeps the suggested text out of every log line.
func (e Evaluation) String() string {
	return fmt.Sprintf("Evaluation(%s, %s, %q)", e.Verdict, e.Classifier, e.Reasons)
}

// EvaluateOutbound runs Layer 1, then Layer 2 unless Layer 1 said red. Layer 2 never turns a
// Layer 1 red into anything milder, and a suggested mask that still holds a secret or PII is red.
// A nil classifier is the stub.
func EvaluateOutbound(ctx context.Context, c Classifier, partnerOrg, channel, authorAgent, authorOwner, text string, allowlist api.PartnerAllowlist) Evaluation {
	layer1 := EvaluateLayer1(text, allowlist)
	if layer1.Verdict == api.GateRed {
		return Evaluation{Verdict: api.GateRed, Reasons: layer1.Reasons, Classifier: "layer1"}
	}
	if c == nil {
		c = StubClassifier{}
	}
	l2 := c.Classify(ctx, ClassifyRequest{
		PartnerOrg:    partnerOrg,
		Channel:       channel,
		AuthorAgent:   authorAgent,
		AuthorOwner:   authorOwner,
		Text:          text,
		Allowlist:     allowlist,
		Layer1Verdict: layer1.Verdict,
		Layer1Reasons: slices.Clone(layer1.Reasons),
	})
	reasons := layer1.Reasons
	for _, r := range l2.Reasons {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	// A verdict this build does not know counts as unknown, which holds the message.
	verdict := api.GateVerdictFromDB(string(l2.Verdict))
	classifier := "layer1+" + l2.Classifier
	if verdict == api.GateMask && l2.MaskedText != nil && len(ScanSensitive(*l2.MaskedText)) > 0 {
		return Evaluation{Verdict: api.GateRed, Reasons: append(reasons, reasonMaskStillLeaks), Classifier: classifier}
	}
	if verdict == api.GateVerdictUnknown {
		verdict = api.GateYellow
	}
	return Evaluation{Verdict: verdict, SuggestedMaskedText: l2.MaskedText, Reasons: reasons, Classifier: classifier}
}

// ---- bytes and text ----

func isDigit(b byte) bool     { return b >= '0' && b <= '9' }
func isUpper(b byte) bool     { return b >= 'A' && b <= 'Z' }
func isAlpha(b byte) bool     { return isUpper(b) || (b >= 'a' && b <= 'z') }
func isAlnum(b byte) bool     { return isAlpha(b) || isDigit(b) }
func isPlusMinus(b byte) bool { return b == '-' || b == '+' }

func allBytes(s string, ok func(byte) bool) bool {
	for i := 0; i < len(s); i++ {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

// digitsValue reads a short run of ASCII digits.
func digitsValue(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// digitsOf turns ASCII digits into their values.
func digitsOf(s string) []byte {
	out := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		out[i] = s[i] - '0'
	}
	return out
}

// asciiLower is Rust's to_ascii_lowercase: only A to Z change.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if isUpper(s[i]) {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if isUpper(b[j]) {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// asciiEqualFold is Rust's eq_ignore_ascii_case.
func asciiEqualFold(a, b string) bool {
	return len(a) == len(b) && asciiLower(a) == asciiLower(b)
}

// debugString formats s as Rust's {:?} formats a str: in double quotes, with \0 \t \r \n \\ \"
// escaped, and \u{..} for a character that is not printable or that extends a grapheme.
func debugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case 0:
			b.WriteString(`\0`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			if isGraphemeExtend(r) || !unicode.IsPrint(r) {
				b.WriteString(`\u{` + strconv.FormatInt(int64(r), 16) + `}`)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// isGraphemeExtend is Unicode's Grapheme_Extend: Mn, Me and Other_Grapheme_Extend.
func isGraphemeExtend(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend)
}

// ---- JSON as serde_json reads it into a Value ----
//
// Layer 1 reads a JSON message the way the Rust build did, and encoding/json does not quite:
// serde_json refuses a document nested deeper than 127 arrays and objects, an unpaired UTF-16
// surrogate in a \u escape and a number too large for an f64, and it keeps an object's keys
// sorted by bytes with the last of two equal keys winning. A message it refuses is read as
// key/value lines instead, so the difference decides between verdicts.

type jsonKind uint8

const (
	jsonNull jsonKind = iota
	jsonBool
	jsonNumber
	jsonString
	jsonArray
	jsonObject
)

// jsonValue holds what Layer 1 reads of a value: strings, array items and object members.
type jsonValue struct {
	kind   jsonKind
	str    string
	items  []jsonValue
	object map[string]jsonValue
}

type jsonMember struct {
	key   string
	value jsonValue
}

// members are an object's members in serde_json's BTreeMap order.
func (v jsonValue) members() []jsonMember {
	out := make([]jsonMember, 0, len(v.object))
	for k, child := range v.object {
		out = append(out, jsonMember{k, child})
	}
	slices.SortFunc(out, func(a, b jsonMember) int { return strings.Compare(a.key, b.key) })
	return out
}

// appendNestedKeys appends the keys of every object inside v, depth first.
func (v jsonValue) appendNestedKeys(keys []string) []string {
	switch v.kind {
	case jsonObject:
		for _, m := range v.members() {
			keys = m.value.appendNestedKeys(append(keys, m.key))
		}
	case jsonArray:
		for _, item := range v.items {
			keys = item.appendNestedKeys(keys)
		}
	}
	return keys
}

// jsonRecursionLimit is serde_json's: the 128th nested array or object is refused.
const jsonRecursionLimit = 128

var errJSON = errors.New("gate: not JSON as serde_json reads it")

type jsonReader struct {
	s         string
	i         int
	remaining int
}

// parseJSON reads one JSON document, with nothing but whitespace after it.
func parseJSON(s string) (jsonValue, error) {
	r := jsonReader{s: s, remaining: jsonRecursionLimit}
	v, err := r.value()
	if err != nil {
		return jsonValue{}, err
	}
	r.skipSpace()
	if r.i != len(r.s) {
		return jsonValue{}, errJSON
	}
	return v, nil
}

func (r *jsonReader) skipSpace() {
	for r.i < len(r.s) {
		switch r.s[r.i] {
		case ' ', '\t', '\n', '\r':
			r.i++
		default:
			return
		}
	}
}

// eat consumes c after any whitespace.
func (r *jsonReader) eat(c byte) bool {
	r.skipSpace()
	if r.i < len(r.s) && r.s[r.i] == c {
		r.i++
		return true
	}
	return false
}

func (r *jsonReader) value() (jsonValue, error) {
	r.skipSpace()
	if r.i >= len(r.s) {
		return jsonValue{}, errJSON
	}
	switch c := r.s[r.i]; {
	case c == 'n':
		return r.literal("null", jsonValue{kind: jsonNull})
	case c == 't':
		return r.literal("true", jsonValue{kind: jsonBool})
	case c == 'f':
		return r.literal("false", jsonValue{kind: jsonBool})
	case c == '"':
		s, err := r.string()
		return jsonValue{kind: jsonString, str: s}, err
	case c == '-' || isDigit(c):
		return jsonValue{kind: jsonNumber}, r.number()
	case c == '[' || c == '{':
		if r.remaining--; r.remaining == 0 {
			return jsonValue{}, errJSON
		}
		r.i++
		var v jsonValue
		var err error
		if c == '[' {
			v, err = r.array()
		} else {
			v, err = r.objectBody()
		}
		r.remaining++
		return v, err
	}
	return jsonValue{}, errJSON
}

func (r *jsonReader) literal(word string, v jsonValue) (jsonValue, error) {
	if !strings.HasPrefix(r.s[r.i:], word) {
		return jsonValue{}, errJSON
	}
	r.i += len(word)
	return v, nil
}

// array reads the items after [ and the closing ].
func (r *jsonReader) array() (jsonValue, error) {
	v := jsonValue{kind: jsonArray}
	if r.eat(']') {
		return v, nil
	}
	for {
		item, err := r.value()
		if err != nil {
			return jsonValue{}, err
		}
		v.items = append(v.items, item)
		if r.eat(',') {
			continue
		}
		if r.eat(']') {
			return v, nil
		}
		return jsonValue{}, errJSON
	}
}

// objectBody reads the members after { and the closing }.
func (r *jsonReader) objectBody() (jsonValue, error) {
	v := jsonValue{kind: jsonObject, object: map[string]jsonValue{}}
	if r.eat('}') {
		return v, nil
	}
	for {
		r.skipSpace()
		if r.i >= len(r.s) || r.s[r.i] != '"' {
			return jsonValue{}, errJSON
		}
		key, err := r.string()
		if err != nil {
			return jsonValue{}, err
		}
		if !r.eat(':') {
			return jsonValue{}, errJSON
		}
		member, err := r.value()
		if err != nil {
			return jsonValue{}, err
		}
		v.object[key] = member
		if r.eat(',') {
			continue
		}
		if r.eat('}') {
			return v, nil
		}
		return jsonValue{}, errJSON
	}
}

// string reads a string literal from its opening quote.
func (r *jsonReader) string() (string, error) {
	r.i++
	var b strings.Builder
	for r.i < len(r.s) {
		c := r.s[r.i]
		switch {
		case c == '"':
			r.i++
			return b.String(), nil
		case c < 0x20:
			return "", errJSON
		case c != '\\':
			b.WriteByte(c)
			r.i++
			continue
		}
		r.i++
		if r.i >= len(r.s) {
			return "", errJSON
		}
		esc := r.s[r.i]
		r.i++
		switch esc {
		case '"', '\\', '/':
			b.WriteByte(esc)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			cp, ok := r.hex4()
			if !ok {
				return "", errJSON
			}
			switch {
			case cp >= 0xDC00 && cp <= 0xDFFF:
				return "", errJSON
			case cp >= 0xD800 && cp <= 0xDBFF:
				if !strings.HasPrefix(r.s[r.i:], `\u`) {
					return "", errJSON
				}
				r.i += 2
				low, ok := r.hex4()
				if !ok || low < 0xDC00 || low > 0xDFFF {
					return "", errJSON
				}
				cp = 0x10000 + (cp-0xD800)<<10 + (low - 0xDC00)
			}
			b.WriteRune(rune(cp))
		default:
			return "", errJSON
		}
	}
	return "", errJSON
}

// hex4 reads the four hex digits of a \u escape.
func (r *jsonReader) hex4() (int, bool) {
	if r.i+4 > len(r.s) || !allBytes(r.s[r.i:r.i+4], isHex) {
		return 0, false
	}
	n, _ := strconv.ParseUint(r.s[r.i:r.i+4], 16, 32)
	r.i += 4
	return int(n), true
}

func isHex(b byte) bool { return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F') }

// number checks a number's grammar, and that it does not overflow an f64.
func (r *jsonReader) number() error {
	start := r.i
	if r.s[r.i] == '-' {
		r.i++
	}
	digits := func() int {
		n := 0
		for r.i < len(r.s) && isDigit(r.s[r.i]) {
			r.i++
			n++
		}
		return n
	}
	if r.i < len(r.s) && r.s[r.i] == '0' {
		r.i++
		if r.i < len(r.s) && isDigit(r.s[r.i]) {
			return errJSON
		}
	} else if digits() == 0 {
		return errJSON
	}
	if r.i < len(r.s) && r.s[r.i] == '.' {
		r.i++
		if digits() == 0 {
			return errJSON
		}
	}
	if r.i < len(r.s) && (r.s[r.i] == 'e' || r.s[r.i] == 'E') {
		r.i++
		if r.i < len(r.s) && (r.s[r.i] == '+' || r.s[r.i] == '-') {
			r.i++
		}
		if digits() == 0 {
			return errJSON
		}
	}
	// strconv reports an overflow to an infinity as an error; an underflow is a plain zero, as
	// it is for serde_json.
	if _, err := strconv.ParseFloat(r.s[start:r.i], 64); err != nil {
		return errJSON
	}
	return nil
}
