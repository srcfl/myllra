//! Partner outbound gatekeeper ("grindvakt"): deterministic Layer 1 (per-partner allowlist +
//! secret/PII scan) and the Layer 2 classifier interface + stub.
//!
//! Myllra holds no intelligence: the server ships only [`StubClassifier`], which makes no LLM
//! or network calls and preserves Layer 1's verdict (default-deny).

use std::cmp::Reverse;
use std::future::Future;
use std::pin::Pin;

use serde_json::Value;

use crate::api::{GateVerdict, PartnerAllowlist};

use super::error::{ApiError, ApiResult};
use super::rules::{self, MAX_ALLOWLIST_ENTRIES, MAX_ALLOWLIST_ENTRY_CHARS};
use super::secrets;

/// Replacement token for detected PII when masking text.
pub const PII_MASK: &str = "[pii removed]";

/// Category of a deterministic sensitive-data finding.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SensitiveKind {
    Secret,
    Pii,
}

/// One secret or PII span found in text. Debug omits byte ranges so logs cannot pinpoint values.
#[derive(Clone, PartialEq, Eq)]
pub struct SensitiveFinding {
    pub start: usize,
    pub end: usize,
    pub kind: SensitiveKind,
    /// Human-safe shape description; never holds the matched text.
    pub shape: &'static str,
}

impl std::fmt::Debug for SensitiveFinding {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "SensitiveFinding({:?}, {})", self.kind, self.shape)
    }
}

/// Validates and normalizes a [`PartnerAllowlist`] before storing it.
///
/// Layer 1 matches topic, object and field *names* only. `allowed_topics` and `allowed_objects`
/// may use a single trailing `*` prefix wildcard; `allowed_fields` is exact names. Regular
/// expressions and per-field value constraints are intentionally out of scope.
pub fn validate_allowlist(raw: PartnerAllowlist) -> ApiResult<PartnerAllowlist> {
    let normalize = |entries: Vec<String>,
                     name: &str,
                     allow_prefix_star: bool|
     -> ApiResult<Vec<String>> {
        if entries.len() > MAX_ALLOWLIST_ENTRIES {
            return Err(ApiError::invalid(format!(
                "{name} may have at most {MAX_ALLOWLIST_ENTRIES} entries."
            )));
        }
        let mut out = Vec::with_capacity(entries.len());
        for entry in entries {
            rules::no_nul(&entry, name)?;
            let trimmed = entry.trim().to_ascii_lowercase();
            if trimmed.is_empty() || trimmed.chars().count() > MAX_ALLOWLIST_ENTRY_CHARS {
                return Err(ApiError::invalid(format!(
                    "Each entry in {name} must be 1 to {MAX_ALLOWLIST_ENTRY_CHARS} characters."
                )));
            }
            if trimmed == "*" {
                return Err(ApiError::invalid(format!(
                    "Bare wildcard \"*\" is not allowed in {name}; name explicit values or prefixes such as \"site:*\"."
                )));
            }
            if !allow_prefix_star && trimmed.contains('*') {
                return Err(ApiError::invalid(format!(
                    "Wildcards are not allowed in {name} ({trimmed:?})."
                )));
            }
            if allow_prefix_star
                && trimmed.contains('*')
                && (!trimmed.ends_with('*') || trimmed[..trimmed.len() - 1].contains('*'))
            {
                return Err(ApiError::invalid(format!(
                    "Only a single trailing '*' wildcard is allowed in {name} ({trimmed:?})."
                )));
            }
            if !out.contains(&trimmed) {
                out.push(trimmed);
            }
        }
        Ok(out)
    };

    Ok(PartnerAllowlist {
        allowed_topics: normalize(raw.allowed_topics, "allowed_topics", true)?,
        allowed_fields: normalize(raw.allowed_fields, "allowed_fields", false)?,
        allowed_objects: normalize(raw.allowed_objects, "allowed_objects", true)?,
    })
}

/// Scans `text` for both secrets (reusing [`secrets::find`]) and deterministic PII shapes.
pub fn scan_sensitive(text: &str) -> Vec<SensitiveFinding> {
    let mut findings: Vec<SensitiveFinding> = secrets::find(text)
        .into_iter()
        .map(|f| SensitiveFinding {
            start: f.start,
            end: f.end,
            kind: SensitiveKind::Secret,
            shape: f.shape,
        })
        .collect();
    findings.extend(find_pii(text));
    // Sort by start ascending, secrets before PII at identical starts, longer spans first.
    findings.sort_by_key(|f| {
        (
            f.start,
            match f.kind {
                SensitiveKind::Secret => 0u8,
                SensitiveKind::Pii => 1u8,
            },
            Reverse(f.end),
        )
    });
    // Drop overlapping spans so callers can mask linearly in a single pass.
    let mut non_overlapping = Vec::with_capacity(findings.len());
    let mut cursor = 0usize;
    for f in findings {
        if f.start >= cursor && f.end > f.start {
            cursor = f.end;
            non_overlapping.push(f);
        }
    }
    non_overlapping
}

/// Masks every secret (using [`secrets::MASK`]) and PII span (using [`PII_MASK`]) in `text`.
pub fn mask_sensitive(text: &str) -> String {
    let findings = scan_sensitive(text);
    if findings.is_empty() {
        return text.to_owned();
    }
    let mut out = String::with_capacity(text.len());
    let mut at = 0usize;
    for f in findings {
        out.push_str(&text[at..f.start]);
        out.push_str(match f.kind {
            SensitiveKind::Secret => secrets::MASK,
            SensitiveKind::Pii => PII_MASK,
        });
        at = f.end;
    }
    out.push_str(&text[at..]);
    out
}

/// Deterministic PII scanner: email addresses, Swedish personnummer/samordningsnummer (Luhn),
/// US SSNs, IBANs (ISO 13616 MOD-97-10), payment cards (Luhn), and international phone numbers.
fn find_pii(text: &str) -> Vec<SensitiveFinding> {
    let mut out = Vec::new();
    find_emails(text, &mut out);
    find_swedish_personnummer(text, &mut out);
    find_us_ssn(text, &mut out);
    find_ibans(text, &mut out);
    find_payment_cards(text, &mut out);
    find_intl_phones(text, &mut out);
    out
}

fn find_emails(text: &str, out: &mut Vec<SensitiveFinding>) {
    let bytes = text.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'@' {
            // Walk backward for local part.
            let mut start = i;
            while start > 0 && is_email_local(bytes[start - 1]) {
                start -= 1;
            }
            // Walk forward for domain part.
            let mut end = i + 1;
            while end < bytes.len() && is_email_domain(bytes[end]) {
                end += 1;
            }
            // Trim trailing dots/hyphens from domain (e.g. sentence-ending period).
            while end > i + 1 && matches!(bytes[end - 1], b'.' | b'-') {
                end -= 1;
            }
            let local = &text[start..i];
            let domain = &text[i + 1..end];
            if is_valid_email(local, domain) {
                out.push(SensitiveFinding {
                    start,
                    end,
                    kind: SensitiveKind::Pii,
                    shape: "email address",
                });
                i = end;
                continue;
            }
        }
        i += 1;
    }
}

fn is_email_local(b: u8) -> bool {
    b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'%' | b'+' | b'-')
}

fn is_email_domain(b: u8) -> bool {
    b.is_ascii_alphanumeric() || matches!(b, b'.' | b'-')
}

fn is_valid_email(local: &str, domain: &str) -> bool {
    if local.is_empty()
        || local.len() > 64
        || local.starts_with('.')
        || local.ends_with('.')
        || local.contains("..")
    {
        return false;
    }
    if domain.len() < 4 || domain.len() > 253 || !domain.contains('.') || domain.contains("..") {
        return false;
    }
    let labels: Vec<&str> = domain.split('.').collect();
    if labels.len() < 2 {
        return false;
    }
    let Some(tld) = labels.last() else {
        return false;
    };
    if !(2..=24).contains(&tld.len()) || !tld.bytes().all(|b| b.is_ascii_alphabetic()) {
        return false;
    }
    labels
        .iter()
        .all(|l| !l.is_empty() && !l.starts_with('-') && !l.ends_with('-') && l.len() <= 63)
}

/// Swedish personnummer / samordningsnummer: `YYYYMMDD-XXXX`, `YYYYMMDD+XXXX`,
/// `YYMMDD-XXXX`, or `YYMMDD+XXXX`, validated with date bounds and the official Luhn check digit.
fn find_swedish_personnummer(text: &str, out: &mut Vec<SensitiveFinding>) {
    let bytes = text.as_bytes();
    let len = bytes.len();
    let mut i = 0;
    while i < len {
        if !bytes[i].is_ascii_digit() {
            i += 1;
            continue;
        }
        if i > 0 && bytes[i - 1].is_ascii_digit() {
            i += 1;
            continue;
        }
        // Try 12-digit form (YYYYMMDD[-+]XXXX) first, then 10-digit form (YYMMDD[-+]XXXX).
        if i + 13 <= len
            && bytes[i..i + 8].iter().all(u8::is_ascii_digit)
            && matches!(bytes[i + 8], b'-' | b'+')
            && bytes[i + 9..i + 13].iter().all(u8::is_ascii_digit)
            && (i + 13 == len || !bytes[i + 13].is_ascii_digit())
            && is_valid_se_pnr_12(&text[i..i + 8], &text[i + 9..i + 13])
        {
            out.push(SensitiveFinding {
                start: i,
                end: i + 13,
                kind: SensitiveKind::Pii,
                shape: "Swedish personal identity number",
            });
            i += 13;
            continue;
        }
        if i + 11 <= len
            && bytes[i..i + 6].iter().all(u8::is_ascii_digit)
            && matches!(bytes[i + 6], b'-' | b'+')
            && bytes[i + 7..i + 11].iter().all(u8::is_ascii_digit)
            && (i + 11 == len || !bytes[i + 11].is_ascii_digit())
            && is_valid_se_pnr_10(&text[i..i + 6], &text[i + 7..i + 11])
        {
            out.push(SensitiveFinding {
                start: i,
                end: i + 11,
                kind: SensitiveKind::Pii,
                shape: "Swedish personal identity number",
            });
            i += 11;
            continue;
        }
        i += 1;
    }
}

fn is_valid_se_pnr_12(ymd: &str, tail: &str) -> bool {
    let century: u32 = ymd[0..2].parse().unwrap_or(0);
    if century != 19 && century != 20 {
        return false;
    }
    is_valid_se_pnr_10(&ymd[2..8], tail)
}

fn is_valid_se_pnr_10(ymd: &str, tail: &str) -> bool {
    let month: u32 = ymd[2..4].parse().unwrap_or(0);
    let day: u32 = ymd[4..6].parse().unwrap_or(0);
    let valid_month = (1..=12).contains(&month);
    // Days 01..=31 for personnummer, 61..=91 for samordningsnummer.
    let valid_day = (1..=31).contains(&day) || (61..=91).contains(&day);
    if !valid_month || !valid_day {
        return false;
    }
    let digits: Vec<u8> = ymd.bytes().chain(tail.bytes()).map(|b| b - b'0').collect();
    luhn_valid(&digits)
}

/// US Social Security Number: `AAA-GG-SSSS`.
fn find_us_ssn(text: &str, out: &mut Vec<SensitiveFinding>) {
    let bytes = text.as_bytes();
    let len = bytes.len();
    let mut i = 0;
    while i + 11 <= len {
        let before_ok = i == 0 || !(bytes[i - 1].is_ascii_digit() || bytes[i - 1] == b'-');
        let after_ok = i + 11 == len || !(bytes[i + 11].is_ascii_digit() || bytes[i + 11] == b'-');
        if before_ok
            && after_ok
            && bytes[i..i + 3].iter().all(u8::is_ascii_digit)
            && bytes[i + 3] == b'-'
            && bytes[i + 4..i + 6].iter().all(u8::is_ascii_digit)
            && bytes[i + 6] == b'-'
            && bytes[i + 7..i + 11].iter().all(u8::is_ascii_digit)
        {
            let area: u32 = text[i..i + 3].parse().unwrap_or(0);
            let group: u32 = text[i + 4..i + 6].parse().unwrap_or(0);
            let serial: u32 = text[i + 7..i + 11].parse().unwrap_or(0);
            if area != 0 && area != 666 && area < 900 && group != 0 && serial != 0 {
                out.push(SensitiveFinding {
                    start: i,
                    end: i + 11,
                    kind: SensitiveKind::Pii,
                    shape: "US social security number",
                });
                i += 11;
                continue;
            }
        }
        i += 1;
    }
}

/// IBAN detection with ISO 13616 MOD-97-10 checksum validation.
fn find_ibans(text: &str, out: &mut Vec<SensitiveFinding>) {
    let bytes = text.as_bytes();
    let len = bytes.len();
    let mut i = 0;
    while i + 15 <= len {
        let before_ok = i == 0 || !bytes[i - 1].is_ascii_alphanumeric();
        if before_ok
            && bytes[i].is_ascii_uppercase()
            && bytes[i + 1].is_ascii_uppercase()
            && bytes[i + 2].is_ascii_digit()
            && bytes[i + 3].is_ascii_digit()
        {
            let mut end = i + 4;
            let mut compact = Vec::with_capacity(34);
            compact.extend_from_slice(&bytes[i..i + 4]);
            while end < len && compact.len() < 34 {
                let b = bytes[end];
                if b.is_ascii_uppercase() || b.is_ascii_digit() {
                    compact.push(b);
                    end += 1;
                } else if b == b' '
                    && end + 1 < len
                    && (bytes[end + 1].is_ascii_uppercase() || bytes[end + 1].is_ascii_digit())
                {
                    end += 1;
                } else {
                    break;
                }
            }
            let after_ok = end == len || !bytes[end].is_ascii_alphanumeric();
            if after_ok && (15..=34).contains(&compact.len()) && iban_mod97_valid(&compact) {
                out.push(SensitiveFinding {
                    start: i,
                    end,
                    kind: SensitiveKind::Pii,
                    shape: "IBAN bank account number",
                });
                i = end;
                continue;
            }
        }
        i += 1;
    }
}

fn iban_mod97_valid(compact: &[u8]) -> bool {
    // Move first 4 chars to the end, expand letters A=10..Z=35, compute mod 97 == 1.
    let mut rem: u32 = 0;
    for &b in compact[4..].iter().chain(&compact[..4]) {
        if b.is_ascii_digit() {
            rem = (rem * 10 + u32::from(b - b'0')) % 97;
        } else if b.is_ascii_uppercase() {
            let val = u32::from(b - b'A') + 10;
            rem = (rem * 100 + val) % 97;
        } else {
            return false;
        }
    }
    rem == 1
}

/// Payment / credit card numbers (Visa, Mastercard, Amex, Discover) validated with Luhn.
fn find_payment_cards(text: &str, out: &mut Vec<SensitiveFinding>) {
    let bytes = text.as_bytes();
    let len = bytes.len();
    let mut i = 0;
    while i < len {
        let before_ok = i == 0 || !bytes[i - 1].is_ascii_alphanumeric();
        if before_ok && matches!(bytes[i], b'2' | b'3' | b'4' | b'5' | b'6') {
            let mut end = i;
            let mut digits = Vec::with_capacity(19);
            let mut prev_sep = false;
            while end < len && digits.len() < 19 {
                let b = bytes[end];
                if b.is_ascii_digit() {
                    digits.push(b - b'0');
                    prev_sep = false;
                    end += 1;
                } else if matches!(b, b' ' | b'-')
                    && !prev_sep
                    && end + 1 < len
                    && bytes[end + 1].is_ascii_digit()
                {
                    prev_sep = true;
                    end += 1;
                } else {
                    break;
                }
            }
            let after_ok = end == len || !bytes[end].is_ascii_alphanumeric();
            if after_ok && is_known_card_shape(&digits) && luhn_valid(&digits) {
                out.push(SensitiveFinding {
                    start: i,
                    end,
                    kind: SensitiveKind::Pii,
                    shape: "payment card number",
                });
                i = end;
                continue;
            }
        }
        i += 1;
    }
}

fn is_known_card_shape(digits: &[u8]) -> bool {
    let n = digits.len();
    if !(13..=19).contains(&n) {
        return false;
    }
    match digits[0] {
        4 => matches!(n, 13 | 16 | 19),
        3 => n == 15 && matches!(digits[1], 4 | 7),
        5 => n == 16 && (1..=5).contains(&digits[1]),
        2 => {
            if n != 16 {
                return false;
            }
            let prefix = u32::from(digits[0]) * 1000
                + u32::from(digits[1]) * 100
                + u32::from(digits[2]) * 10
                + u32::from(digits[3]);
            (2221..=2720).contains(&prefix)
        }
        6 => {
            if n != 16 {
                return false;
            }
            (digits[1] == 5) || (digits[1] == 0 && digits[2] == 1 && digits[3] == 1)
        }
        _ => false,
    }
}

/// International phone numbers (`+<country><digits>`, 8..=15 digits total).
fn find_intl_phones(text: &str, out: &mut Vec<SensitiveFinding>) {
    let bytes = text.as_bytes();
    let len = bytes.len();
    let mut i = 0;
    while i + 9 <= len {
        let before_ok = i == 0 || !(bytes[i - 1].is_ascii_alphanumeric() || bytes[i - 1] == b'+');
        if before_ok && bytes[i] == b'+' && bytes[i + 1].is_ascii_digit() && bytes[i + 1] != b'0' {
            let mut end = i + 1;
            let mut digits = 0usize;
            let mut last_digit_end = i + 1;
            while end < len {
                let b = bytes[end];
                if b.is_ascii_digit() {
                    digits += 1;
                    end += 1;
                    last_digit_end = end;
                } else if matches!(b, b' ' | b'-' | b'(' | b')') && digits > 0 && digits < 15 {
                    end += 1;
                } else {
                    break;
                }
            }
            let after_ok = last_digit_end == len || !bytes[last_digit_end].is_ascii_digit();
            if after_ok && (8..=15).contains(&digits) {
                out.push(SensitiveFinding {
                    start: i,
                    end: last_digit_end,
                    kind: SensitiveKind::Pii,
                    shape: "phone number",
                });
                i = last_digit_end;
                continue;
            }
        }
        i += 1;
    }
}

fn luhn_valid(digits: &[u8]) -> bool {
    if digits.len() < 2 {
        return false;
    }
    let mut sum: u32 = 0;
    let mut double = false;
    for &d in digits.iter().rev() {
        let mut v = u32::from(d);
        if double {
            v *= 2;
            if v > 9 {
                v -= 9;
            }
        }
        sum += v;
        double = !double;
    }
    sum.is_multiple_of(10)
}

// ---- Layer 1: deterministic allowlist + secret/PII evaluation -------------------------------

/// Output of deterministic Gate Layer 1.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Layer1Result {
    pub verdict: GateVerdict,
    pub reasons: Vec<String>,
}

/// Evaluates an outbound partner-channel message deterministically against `allowlist` and the
/// secret/PII scanner.
///
/// Rules:
/// 1. Any secret or PII match is immediately `Red` (overrides any allowlist).
/// 2. Default-deny: an empty allowlist, unstructured prose, or any unallowlisted topic, object,
///    or field produces `Yellow` (routes to the owner approval queue).
/// 3. Only structured payloads (JSON object or `key: value` / `key=value` lines) whose topic,
///    object, and fields all satisfy the configured allowlist produce `Green`.
pub fn evaluate_layer1(text: &str, allowlist: &PartnerAllowlist) -> Layer1Result {
    let sensitive = scan_sensitive(text);
    if !sensitive.is_empty() {
        let mut reasons = Vec::new();
        for f in sensitive {
            let tag = match f.kind {
                SensitiveKind::Secret => format!("secret detected: {}", f.shape),
                SensitiveKind::Pii => format!("pii detected: {}", f.shape),
            };
            if !reasons.contains(&tag) {
                reasons.push(tag);
            }
        }
        return Layer1Result {
            verdict: GateVerdict::Red,
            reasons,
        };
    }

    let allowlist_empty = allowlist.allowed_topics.is_empty()
        && allowlist.allowed_fields.is_empty()
        && allowlist.allowed_objects.is_empty();
    if allowlist_empty {
        return Layer1Result {
            verdict: GateVerdict::Yellow,
            reasons: vec!["partner allowlist is empty (default-deny)".to_owned()],
        };
    }

    let Some(parsed) = parse_structured(text) else {
        return Layer1Result {
            verdict: GateVerdict::Yellow,
            reasons: vec!["unstructured message requires owner approval (default-deny)".to_owned()],
        };
    };

    let mut violations = Vec::new();
    let mut matched_any = false;

    // Topic check.
    if !allowlist.allowed_topics.is_empty() {
        match &parsed.topic {
            Some(t) if matches_any_pattern(t, &allowlist.allowed_topics) => {
                matched_any = true;
            }
            Some(t) => violations.push(format!("topic \"{t}\" is not in allowed_topics")),
            None => violations.push("missing required allowlisted topic".to_owned()),
        }
    } else if let Some(t) = &parsed.topic {
        violations.push(format!("topic \"{t}\" is not allowlisted"));
    }

    // Object check.
    if !allowlist.allowed_objects.is_empty() {
        match &parsed.object {
            Some(o) if matches_any_pattern(o, &allowlist.allowed_objects) => {
                matched_any = true;
            }
            Some(o) => violations.push(format!("object \"{o}\" is not in allowed_objects")),
            None => violations.push("missing required allowlisted object".to_owned()),
        }
    } else if let Some(o) = &parsed.object {
        violations.push(format!("object \"{o}\" is not allowlisted"));
    }

    // Field checks.
    for field in &parsed.fields {
        let lower = field.to_ascii_lowercase();
        if allowlist
            .allowed_fields
            .iter()
            .any(|a| a.eq_ignore_ascii_case(&lower))
        {
            matched_any = true;
        } else {
            violations.push(format!("field \"{field}\" is not in allowed_fields"));
        }
    }

    if !violations.is_empty() {
        return Layer1Result {
            verdict: GateVerdict::Yellow,
            reasons: violations,
        };
    }
    if !matched_any {
        return Layer1Result {
            verdict: GateVerdict::Yellow,
            reasons: vec!["message matched no allowlist rule (default-deny)".to_owned()],
        };
    }

    Layer1Result {
        verdict: GateVerdict::Green,
        reasons: vec!["matched partner allowlist with no secrets or PII".to_owned()],
    }
}

fn matches_any_pattern(value: &str, patterns: &[String]) -> bool {
    let lower = value.trim().to_ascii_lowercase();
    if lower.is_empty() {
        return false;
    }
    patterns.iter().any(|p| {
        let pat = p.trim().to_ascii_lowercase();
        if let Some(prefix) = pat.strip_suffix('*') {
            !prefix.is_empty() && lower.starts_with(prefix)
        } else {
            lower == pat
        }
    })
}

struct ParsedStructured {
    topic: Option<String>,
    object: Option<String>,
    fields: Vec<String>,
}

/// Parses either a top-level JSON object or a strict line-based `key: value` / `key=value` payload.
fn parse_structured(text: &str) -> Option<ParsedStructured> {
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.starts_with('{')
        && let Ok(Value::Object(map)) = serde_json::from_str::<Value>(trimmed)
    {
        return parse_json_object(&map);
    }
    parse_kv_lines(trimmed)
}

fn parse_json_object(map: &serde_json::Map<String, Value>) -> Option<ParsedStructured> {
    let mut topic = None;
    let mut object = None;
    let mut fields = Vec::new();
    for (k, v) in map {
        if k.eq_ignore_ascii_case("topic") {
            let s = v.as_str()?;
            topic = Some(s.trim().to_owned());
        } else if k.eq_ignore_ascii_case("object") {
            let s = v.as_str()?;
            object = Some(s.trim().to_owned());
        } else {
            fields.push(k.clone());
            collect_nested_keys(v, &mut fields);
        }
    }
    Some(ParsedStructured {
        topic,
        object,
        fields,
    })
}

fn collect_nested_keys(v: &Value, fields: &mut Vec<String>) {
    match v {
        Value::Object(map) => {
            for (k, child) in map {
                fields.push(k.clone());
                collect_nested_keys(child, fields);
            }
        }
        Value::Array(items) => {
            for item in items {
                collect_nested_keys(item, fields);
            }
        }
        _ => {}
    }
}

fn parse_kv_lines(trimmed: &str) -> Option<ParsedStructured> {
    let mut topic = None;
    let mut object = None;
    let mut fields = Vec::new();
    let mut saw_any = false;
    for raw_line in trimmed.lines() {
        let line = raw_line.trim();
        if line.is_empty() {
            continue;
        }
        let (key, val) = split_kv(line)?;
        saw_any = true;
        if key.eq_ignore_ascii_case("topic") {
            if topic.is_some() {
                return None;
            }
            topic = Some(val.to_owned());
        } else if key.eq_ignore_ascii_case("object") {
            if object.is_some() {
                return None;
            }
            object = Some(val.to_owned());
        } else {
            fields.push(key.to_owned());
        }
    }
    saw_any.then_some(ParsedStructured {
        topic,
        object,
        fields,
    })
}

fn split_kv(line: &str) -> Option<(&str, &str)> {
    let colon = line.find(':');
    let eq = line.find('=');
    let sep = match (colon, eq) {
        (Some(c), Some(e)) => c.min(e),
        (Some(c), None) => c,
        (None, Some(e)) => e,
        (None, None) => return None,
    };
    let key = line[..sep].trim();
    let val = line[sep + 1..].trim();
    if key.is_empty()
        || val.is_empty()
        || !key
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.'))
    {
        return None;
    }
    Some((key, val))
}

// ---- Layer 2: LLM classifier interface & stub -----------------------------------------------

/// Context passed to a Gate Layer 2 classifier. Does not implement `Debug` with raw text.
#[derive(Clone)]
pub struct ClassifyRequest<'a> {
    pub partner_org: &'a str,
    pub channel: &'a str,
    pub author_agent: &'a str,
    pub author_owner: &'a str,
    pub text: &'a str,
    pub allowlist: &'a PartnerAllowlist,
    pub layer1_verdict: GateVerdict,
    pub layer1_reasons: &'a [String],
}

/// Decision returned by a Gate Layer 2 classifier.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ClassifyOutcome {
    pub verdict: GateVerdict,
    /// Suggested replacement text when `verdict == GateVerdict::Mask`.
    pub masked_text: Option<String>,
    /// Secret-free rationale lines for the audit log and approval queue.
    pub reasons: Vec<String>,
    /// Name of the classifier implementation.
    pub classifier: &'static str,
}

/// Async trait for Gate Layer 2 classification (`green` / `yellow` / `red` / `mask`).
///
/// Myllra itself holds no intelligence and makes no LLM calls: the server ships only
/// [`StubClassifier`]. External classifiers may be plugged in via tests or out-of-process agents
/// reviewing the queue over MCP/REST.
pub trait GateClassifier: Send + Sync {
    fn name(&self) -> &'static str;

    fn classify<'a>(
        &'a self,
        req: ClassifyRequest<'a>,
    ) -> Pin<Box<dyn Future<Output = ClassifyOutcome> + Send + 'a>>;
}

/// Default Layer 2 stub shipped in Myllra: makes no LLM calls and preserves Layer 1's verdict.
#[derive(Debug, Default, Clone, Copy)]
pub struct StubClassifier;

impl GateClassifier for StubClassifier {
    fn name(&self) -> &'static str {
        "stub"
    }

    fn classify<'a>(
        &'a self,
        req: ClassifyRequest<'a>,
    ) -> Pin<Box<dyn Future<Output = ClassifyOutcome> + Send + 'a>> {
        let verdict = req.layer1_verdict;
        Box::pin(async move {
            ClassifyOutcome {
                verdict,
                masked_text: None,
                reasons: Vec::new(),
                classifier: "stub",
            }
        })
    }
}

/// Combined result of running Gate Layer 1 + Layer 2 on an outbound message.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GateEvaluation {
    pub verdict: GateVerdict,
    pub suggested_masked_text: Option<String>,
    pub reasons: Vec<String>,
    pub classifier: String,
}

/// Runs Layer 1 deterministically, then invokes Layer 2 (`classifier`) unless Layer 1 already
/// blocked the message as `Red`. Layer 2 can never downgrade a Layer 1 `Red` verdict.
pub async fn evaluate_outbound(
    classifier: &dyn GateClassifier,
    partner_org: &str,
    channel: &str,
    author_agent: &str,
    author_owner: &str,
    text: &str,
    allowlist: &PartnerAllowlist,
) -> GateEvaluation {
    let layer1 = evaluate_layer1(text, allowlist);
    if layer1.verdict == GateVerdict::Red {
        return GateEvaluation {
            verdict: GateVerdict::Red,
            suggested_masked_text: None,
            reasons: layer1.reasons,
            classifier: "layer1".to_owned(),
        };
    }

    let l2 = classifier
        .classify(ClassifyRequest {
            partner_org,
            channel,
            author_agent,
            author_owner,
            text,
            allowlist,
            layer1_verdict: layer1.verdict,
            layer1_reasons: &layer1.reasons,
        })
        .await;

    let mut reasons = layer1.reasons;
    for r in l2.reasons {
        if !reasons.contains(&r) {
            reasons.push(r);
        }
    }

    // Defensive check: if Layer 2 suggests masked text that still contains a secret/PII, block it.
    if l2.verdict == GateVerdict::Mask
        && let Some(ref masked) = l2.masked_text
        && !scan_sensitive(masked).is_empty()
    {
        reasons.push("layer2 suggested mask still contains secret or PII".to_owned());
        return GateEvaluation {
            verdict: GateVerdict::Red,
            suggested_masked_text: None,
            reasons,
            classifier: format!("layer1+{}", l2.classifier),
        };
    }

    let final_verdict = match l2.verdict {
        GateVerdict::Unknown => GateVerdict::Yellow,
        other => other,
    };

    GateEvaluation {
        verdict: final_verdict,
        suggested_masked_text: l2.masked_text,
        reasons,
        classifier: format!("layer1+{}", l2.classifier),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_allowlist() -> PartnerAllowlist {
        PartnerAllowlist {
            allowed_topics: vec!["grid-flex".into(), "status-*".into()],
            allowed_fields: vec!["power_kw".into(), "state".into(), "timestamp".into()],
            allowed_objects: vec!["site:se-*".into(), "meter:01".into()],
        }
    }

    #[test]
    fn empty_allowlist_is_default_deny_yellow() {
        let res = evaluate_layer1(
            r#"{"topic": "grid-flex", "power_kw": 12}"#,
            &PartnerAllowlist::default(),
        );
        assert_eq!(res.verdict, GateVerdict::Yellow);
    }

    #[test]
    fn allowlisted_json_and_kv_are_green() {
        let al = sample_allowlist();
        let json_msg =
            r#"{"topic": "grid-flex", "object": "site:se-01", "power_kw": 42.5, "state": "ok"}"#;
        assert_eq!(evaluate_layer1(json_msg, &al).verdict, GateVerdict::Green);

        let kv_msg =
            "topic: status-daily\nobject: meter:01\npower_kw: 15\ntimestamp=2026-12-04T12:00Z";
        assert_eq!(evaluate_layer1(kv_msg, &al).verdict, GateVerdict::Green);
    }

    #[test]
    fn unallowlisted_field_topic_object_or_prose_is_yellow() {
        let al = sample_allowlist();
        assert_eq!(
            evaluate_layer1("Hey partner, here is an update.", &al).verdict,
            GateVerdict::Yellow
        );
        let extra_field =
            r#"{"topic": "grid-flex", "object": "site:se-01", "power_kw": 10, "margin_eur": 99}"#;
        let res = evaluate_layer1(extra_field, &al);
        assert_eq!(res.verdict, GateVerdict::Yellow);
        assert!(res.reasons.iter().any(|r| r.contains("margin_eur")));

        let bad_topic = r#"{"topic": "pricing", "object": "site:se-01", "power_kw": 10}"#;
        assert_eq!(evaluate_layer1(bad_topic, &al).verdict, GateVerdict::Yellow);

        let bad_obj = r#"{"topic": "grid-flex", "object": "site:us-99", "power_kw": 10}"#;
        assert_eq!(evaluate_layer1(bad_obj, &al).verdict, GateVerdict::Yellow);
    }

    #[test]
    fn secrets_and_pii_are_red_even_inside_allowlisted_payload() {
        let al = sample_allowlist();
        let secret_msg = r#"{"topic": "grid-flex", "object": "site:se-01", "state": "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"}"#;
        let res = evaluate_layer1(secret_msg, &al);
        assert_eq!(res.verdict, GateVerdict::Red);
        assert!(res.reasons.iter().any(|r| r.contains("sk-ant-")));
        // Never leak the actual secret in reasons.
        assert!(
            !res.reasons
                .iter()
                .any(|r| r.contains("abcdefghijklmnopqrstuvwxyz"))
        );

        let email_msg = r#"{"topic": "grid-flex", "object": "site:se-01", "state": "contact alice@sourceful.energy"}"#;
        let res = evaluate_layer1(email_msg, &al);
        assert_eq!(res.verdict, GateVerdict::Red);
        assert!(res.reasons.iter().any(|r| r.contains("email address")));

        // Mentions are NOT emails.
        let mention_msg =
            r#"{"topic": "grid-flex", "object": "site:se-01", "state": "ping @fredrik ok"}"#;
        assert_eq!(
            evaluate_layer1(mention_msg, &al).verdict,
            GateVerdict::Green
        );
    }

    #[test]
    fn pii_shapes_and_masking() {
        // Valid Swedish personnummer (850709-9805 passes Luhn).
        let pnr = "Customer 19121212-1212 called +46 70 123 45 67";
        let findings = scan_sensitive(pnr);
        assert_eq!(findings.len(), 2);
        assert_eq!(
            mask_sensitive(pnr),
            "Customer [pii removed] called [pii removed]"
        );

        // Invalid checksum date-like string should NOT trigger personnummer.
        assert!(scan_sensitive("20261204-0000").is_empty());

        // Valid Swedish IBAN (SE45 5000 0000 0583 9825 7466 passes MOD-97).
        assert_eq!(
            mask_sensitive("Pay SE45 5000 0000 0583 9825 7466 now"),
            "Pay [pii removed] now"
        );

        // US SSN.
        assert_eq!(mask_sensitive("SSN 123-45-6789"), "SSN [pii removed]");

        // Luhn-valid Visa test number (4111-1111-1111-1111).
        assert_eq!(
            mask_sensitive("card 4111-1111-1111-1111"),
            "card [pii removed]"
        );

        // Secret + PII together reuse secrets::MASK and PII_MASK.
        let both = "token ghp_AbCdEfGhIjKlMnOp0123 mail bob@example.com";
        assert_eq!(
            mask_sensitive(both),
            "token [secret removed] mail [pii removed]"
        );
    }

    #[test]
    fn allowlist_validation_rejects_bare_wildcard() {
        assert!(
            validate_allowlist(PartnerAllowlist {
                allowed_topics: vec!["*".into()],
                ..Default::default()
            })
            .is_err()
        );
        assert!(
            validate_allowlist(PartnerAllowlist {
                allowed_fields: vec!["power_*".into()],
                ..Default::default()
            })
            .is_err()
        );
        let ok = validate_allowlist(PartnerAllowlist {
            allowed_topics: vec!["Grid-*".into()],
            allowed_fields: vec!["Power_KW".into()],
            allowed_objects: vec!["Site:SE-*".into()],
        })
        .unwrap();
        assert_eq!(ok.allowed_topics, vec!["grid-*"]);
        assert_eq!(ok.allowed_fields, vec!["power_kw"]);
        assert_eq!(ok.allowed_objects, vec!["site:se-*"]);
    }

    struct FixedClassifier(GateVerdict, Option<&'static str>);
    impl GateClassifier for FixedClassifier {
        fn name(&self) -> &'static str {
            "test-mock"
        }

        fn classify<'a>(
            &'a self,
            _req: ClassifyRequest<'a>,
        ) -> Pin<Box<dyn Future<Output = ClassifyOutcome> + Send + 'a>> {
            let verdict = self.0;
            let masked_text = self.1.map(str::to_owned);
            Box::pin(async move {
                ClassifyOutcome {
                    verdict,
                    masked_text,
                    reasons: vec!["mock classifier verdict".to_owned()],
                    classifier: "test-mock",
                }
            })
        }
    }

    #[tokio::test]
    async fn layer2_stub_preserves_layer1_and_cannot_downgrade_red() {
        let al = sample_allowlist();
        let stub = StubClassifier;
        let yellow = evaluate_outbound(&stub, "acme", "partner:acme", "a", "o", "hello", &al).await;
        assert_eq!(yellow.verdict, GateVerdict::Yellow);
        assert_eq!(yellow.classifier, "layer1+stub");

        // Even a classifier that always says Green cannot override Layer 1 Red.
        let green_mock = FixedClassifier(GateVerdict::Green, None);
        let red = evaluate_outbound(
            &green_mock,
            "acme",
            "partner:acme",
            "a",
            "o",
            "secret AKIAIOSFODNN7EXAMPLE",
            &al,
        )
        .await;
        assert_eq!(red.verdict, GateVerdict::Red);
        assert_eq!(red.classifier, "layer1");

        // Layer 2 Mask with clean text is preserved.
        let mask_mock = FixedClassifier(GateVerdict::Mask, Some("sanitized summary"));
        let masked = evaluate_outbound(
            &mask_mock,
            "acme",
            "partner:acme",
            "a",
            "o",
            "free text",
            &al,
        )
        .await;
        assert_eq!(masked.verdict, GateVerdict::Mask);
        assert_eq!(
            masked.suggested_masked_text.as_deref(),
            Some("sanitized summary")
        );
    }
}
