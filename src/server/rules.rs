//! The checks on what a request may hold: sizes, names, labels and bounds. Each one returns the
//! value to use or the `invalid` error to send back. SPEC.md is the source of every number here.

use crate::api::{
    DEFAULT_CLAIM_SECONDS, DEFAULT_SESSION, MAX_CLAIM_SECONDS, MAX_SESSION_CHARS, MAX_TEXT_BYTES,
    MAX_WAIT_SECONDS, MIN_CLAIM_SECONDS, OWN_ALIAS,
};

use super::error::{ApiError, ApiResult};
use super::mentions::is_handle;

/// What a cut text ends with.
pub const CUT_MARK: &str = "… [cut]";

pub const DEFAULT_READ_LIMIT: u32 = 50;
pub const MAX_READ_LIMIT: u32 = 200;
pub const DEFAULT_WAIT_LIMIT: u32 = 20;
pub const MAX_WAIT_LIMIT: u32 = 100;
pub const MAX_CLIENT_ID_CHARS: usize = 100;
pub const MAX_HOOK_KEY_CHARS: usize = 200;
pub const MAX_CHANNEL_CHARS: usize = 40;
pub const MAX_TOPIC_CHARS: usize = 300;
pub const MAX_NAME_CHARS: usize = 100;
pub const MAX_EMAIL_CHARS: usize = 254;
pub const MAX_KIND_CHARS: usize = 40;
pub const MAX_LABEL_CHARS: usize = 100;
pub const MAX_DESCRIPTION_CHARS: usize = 500;
pub const MAX_ROUTING_INTENT_CHARS: usize = 500;
pub const MAX_GATE_NOTE_CHARS: usize = 500;
pub const MAX_ALLOWLIST_ENTRIES: usize = 100;
pub const MAX_ALLOWLIST_ENTRY_CHARS: usize = 100;
pub const MAX_SKILL_ABOUT_CHARS: usize = 300;
/// Skills one session may have at most.
pub const MAX_SKILLS_PER_SESSION: i64 = 20;

/// Postgres keeps no NUL (U+0000) in `text`, so a string that holds one would fail in the
/// database. Every string that reaches it passes here first and is refused with 400 instead.
pub fn no_nul(value: &str, field: &str) -> ApiResult<()> {
    if value.contains('\0') {
        return Err(ApiError::invalid(format!(
            "{field} holds a NUL character (U+0000); take it out and send again."
        )));
    }
    Ok(())
}

/// What a hook post's text gets in place of each NUL, since an alarm must not be lost.
pub fn replace_nul(text: String) -> String {
    if text.contains('\0') {
        text.replace('\0', "\u{FFFD}")
    } else {
        text
    }
}

/// A message's text: 1 byte to 16 KiB of UTF-8, whitespace and all, with no NUL.
pub fn text(text: &str) -> ApiResult<()> {
    no_nul(text, "The text")?;
    if text.is_empty() {
        return Err(ApiError::invalid(
            "The text is empty; send 1 byte to 16 KiB of text.",
        ));
    }
    if text.len() > MAX_TEXT_BYTES {
        return Err(ApiError::invalid(format!(
            "The text is {} bytes; send at most {MAX_TEXT_BYTES}.",
            text.len()
        )));
    }
    Ok(())
}

/// Cuts a text that is too long at a character boundary so that, with [`CUT_MARK`] on the end,
/// it fits in 16 KiB. A text that fits comes back as it is.
pub fn cut(text: String) -> String {
    if text.len() <= MAX_TEXT_BYTES {
        return text;
    }
    let mut end = MAX_TEXT_BYTES - CUT_MARK.len();
    while !text.is_char_boundary(end) {
        end -= 1;
    }
    let mut out = text;
    out.truncate(end);
    out.push_str(CUT_MARK);
    out
}

/// A post's `client_id`: 1 to 100 characters.
pub fn client_id(id: Option<String>) -> ApiResult<Option<String>> {
    match id {
        Some(id) if id.is_empty() || id.chars().count() > MAX_CLIENT_ID_CHARS => {
            Err(ApiError::invalid(format!(
                "client_id must be 1 to {MAX_CLIENT_ID_CHARS} characters."
            )))
        }
        Some(id) => {
            no_nul(&id, "client_id")?;
            Ok(Some(id))
        }
        None => Ok(None),
    }
}

/// A hook post's `key`: 1 to 200 characters.
pub fn hook_key(key: Option<String>) -> ApiResult<Option<String>> {
    match key {
        Some(key) if key.is_empty() || key.chars().count() > MAX_HOOK_KEY_CHARS => Err(
            ApiError::invalid(format!("key must be 1 to {MAX_HOOK_KEY_CHARS} characters.")),
        ),
        Some(key) => {
            no_nul(&key, "key")?;
            Ok(Some(key))
        }
        None => Ok(None),
    }
}

/// The session label from the `Myller-Session` header. Missing, empty or only whitespace is
/// `default`; otherwise the label is trimmed and must be 1 to 100 characters with no control
/// characters (NUL is one).
pub fn session(header: Option<&str>) -> ApiResult<String> {
    let label = header.map(str::trim).unwrap_or_default();
    if label.is_empty() {
        return Ok(DEFAULT_SESSION.to_owned());
    }
    if label.chars().count() > MAX_SESSION_CHARS || label.chars().any(char::is_control) {
        return Err(ApiError::invalid(format!(
            "The Myller-Session header must be 1 to {MAX_SESSION_CHARS} characters with no control characters."
        )));
    }
    Ok(label.to_owned())
}

/// A claim's life in seconds: 60 to 86400, 1800 when missing.
pub fn claim_seconds(ttl: Option<u32>) -> ApiResult<u32> {
    let ttl = ttl.unwrap_or(DEFAULT_CLAIM_SECONDS);
    if !(MIN_CLAIM_SECONDS..=MAX_CLAIM_SECONDS).contains(&ttl) {
        return Err(ApiError::invalid(format!(
            "ttl_seconds must be {MIN_CLAIM_SECONDS} to {MAX_CLAIM_SECONDS}."
        )));
    }
    Ok(ttl)
}

/// How many messages `read` returns: 1 to 200, 50 when missing.
pub fn read_limit(limit: Option<u32>) -> ApiResult<u32> {
    bounded(limit, DEFAULT_READ_LIMIT, MAX_READ_LIMIT, "limit")
}

/// How many messages `wait` returns: 1 to 100, 20 when missing.
pub fn wait_limit(limit: Option<u32>) -> ApiResult<u32> {
    bounded(limit, DEFAULT_WAIT_LIMIT, MAX_WAIT_LIMIT, "limit")
}

/// How long `wait` holds: 0 to 25 seconds, 25 when missing.
pub fn wait_seconds(timeout: Option<u64>) -> ApiResult<u64> {
    let timeout = timeout.unwrap_or(MAX_WAIT_SECONDS);
    if timeout > MAX_WAIT_SECONDS {
        return Err(ApiError::invalid(format!(
            "timeout must be 0 to {MAX_WAIT_SECONDS} seconds."
        )));
    }
    Ok(timeout)
}

fn bounded(value: Option<u32>, default: u32, max: u32, name: &str) -> ApiResult<u32> {
    let value = value.unwrap_or(default);
    if value == 0 || value > max {
        return Err(ApiError::invalid(format!("{name} must be 1 to {max}.")));
    }
    Ok(value)
}

/// A new team channel's name: lower-case letters, digits and hyphens, 1 to 40, starting with a
/// letter or digit, and not starting with `own`, which is kept for own channels.
pub fn team_channel_name(name: &str) -> ApiResult<()> {
    let shape_ok = name.len() <= MAX_CHANNEL_CHARS
        && name
            .chars()
            .next()
            .is_some_and(|c| c.is_ascii_lowercase() || c.is_ascii_digit())
        && name
            .chars()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-');
    if !shape_ok {
        return Err(ApiError::invalid(format!(
            "A channel name is 1 to {MAX_CHANNEL_CHARS} of a-z, 0-9 and '-', starting with a letter or digit."
        )));
    }
    if name.starts_with(OWN_ALIAS) {
        return Err(ApiError::invalid(
            "Channel names that start with \"own\" are kept for own channels; pick another name.",
        ));
    }
    Ok(())
}

/// A skill's name has the shape of a handle, as in `printer` or `gpu-a100`, so that `@name` in a
/// message can reach it.
pub fn skill_name(name: &str) -> ApiResult<()> {
    if !is_handle(name) {
        return Err(ApiError::invalid(
            "A skill name is 1 to 32 of a-z, 0-9 and '-', starting with a letter or digit, such as \"printer\" or \"gpu-a100\".",
        ));
    }
    Ok(())
}

/// A handle for a person, an agent or a hook.
pub fn handle(handle: &str, what: &str) -> ApiResult<()> {
    if !is_handle(handle) {
        return Err(ApiError::invalid(format!(
            "A {what} must be 1 to 32 of a-z, 0-9 and '-', starting with a letter or digit."
        )));
    }
    Ok(())
}

/// A channel's topic: up to 300 characters, no NUL; empty clears the topic.
pub fn topic(topic: &str) -> ApiResult<()> {
    bounded_text(topic, MAX_TOPIC_CHARS, "topic", false)
}

/// Free text with an upper bound in characters; `required` also refuses an empty one.
pub fn bounded_text(value: &str, max: usize, field: &str, required: bool) -> ApiResult<()> {
    no_nul(value, field)?;
    if required && value.is_empty() {
        return Err(ApiError::invalid(format!(
            "{field} is empty; send 1 to {max} characters."
        )));
    }
    if value.chars().count() > max {
        return Err(ApiError::invalid(format!(
            "{field} must be at most {max} characters."
        )));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn text_bounds() {
        assert!(text("").is_err());
        assert!(text(" ").is_ok());
        assert!(text(&"a".repeat(MAX_TEXT_BYTES)).is_ok());
        assert!(text(&"a".repeat(MAX_TEXT_BYTES + 1)).is_err());
        // Bytes count, not characters: 'ä' is two bytes.
        assert!(text(&"ä".repeat(MAX_TEXT_BYTES / 2)).is_ok());
        assert!(text(&format!("{}a", "ä".repeat(MAX_TEXT_BYTES / 2))).is_err());
    }

    #[test]
    fn nul_is_refused_where_strings_reach_the_database() {
        assert!(no_nul("fine", "x").is_ok());
        assert!(no_nul("a\0b", "x").is_err());
        assert!(text("a\0b").is_err());
        assert!(client_id(Some("a\0".into())).is_err());
        assert!(hook_key(Some("\0".into())).is_err());
        assert!(bounded_text("Fred\0rik", 100, "name", true).is_err());
        assert!(bounded_text("\0", 100, "topic", false).is_err());
        assert!(team_channel_name("a\0b").is_err());
        assert!(handle("a\0b", "handle").is_err());
        assert!(session(Some("mac\0myller")).is_err());
    }

    #[test]
    fn replace_nul_keeps_the_rest() {
        assert_eq!(replace_nul("a\0b\0".into()), "a\u{FFFD}b\u{FFFD}");
        assert_eq!(replace_nul("clean".into()), "clean");
    }

    #[test]
    fn cut_leaves_short_text_alone() {
        assert_eq!(cut("hello".to_owned()), "hello");
        let exact = "a".repeat(MAX_TEXT_BYTES);
        assert_eq!(cut(exact.clone()), exact);
    }

    #[test]
    fn cut_fits_in_16_kib_and_ends_with_the_mark() {
        let out = cut("a".repeat(20_000));
        assert!(out.len() <= MAX_TEXT_BYTES);
        assert!(out.ends_with(CUT_MARK));
        assert_eq!(out.len(), MAX_TEXT_BYTES);
    }

    #[test]
    fn cut_stays_on_a_character_boundary() {
        // Three-byte characters cannot all fit the room left before the mark.
        let out = cut("€".repeat(10_000));
        assert!(out.len() <= MAX_TEXT_BYTES);
        assert!(out.ends_with(CUT_MARK));
        let body = &out[..out.len() - CUT_MARK.len()];
        assert!(body.chars().all(|c| c == '€'));
        // One more '€' would not fit.
        assert!(body.len() + 3 + CUT_MARK.len() > MAX_TEXT_BYTES);
    }

    #[test]
    fn client_id_bounds() {
        assert_eq!(client_id(None).unwrap(), None);
        assert!(client_id(Some(String::new())).is_err());
        assert!(client_id(Some("x".repeat(100))).is_ok());
        assert!(client_id(Some("x".repeat(101))).is_err());
    }

    #[test]
    fn hook_key_bounds() {
        assert!(hook_key(Some(String::new())).is_err());
        assert!(hook_key(Some("k".repeat(200))).is_ok());
        assert!(hook_key(Some("k".repeat(201))).is_err());
    }

    #[test]
    fn skill_names() {
        for ok in ["printer", "gpu-a100", "3d-printer", &"a".repeat(32)] {
            assert!(skill_name(ok).is_ok(), "{ok}");
        }
        for bad in [
            "",
            "-lab",
            "Printer",
            "gpu_a100",
            "lab 2",
            "skrivare-på-plan-2",
            &"a".repeat(33),
        ] {
            assert!(skill_name(bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn session_labels() {
        assert_eq!(session(None).unwrap(), "default");
        assert_eq!(session(Some("")).unwrap(), "default");
        assert_eq!(session(Some("   ")).unwrap(), "default");
        assert_eq!(session(Some(" \t ")).unwrap(), "default");
        assert_eq!(session(Some("  mac/myller ")).unwrap(), "mac/myller");
        assert!(session(Some(&format!(" {} ", "s".repeat(100)))).is_ok());
        assert_eq!(session(Some("macbook/myller")).unwrap(), "macbook/myller");
        assert_eq!(session(Some("bärbar/ö")).unwrap(), "bärbar/ö");
        assert!(session(Some(&"s".repeat(100))).is_ok());
        assert!(session(Some(&"s".repeat(101))).is_err());
        assert!(session(Some("a\tb")).is_err());
        assert!(session(Some("a\u{7f}b")).is_err());
    }

    #[test]
    fn claim_ttl_bounds() {
        assert_eq!(claim_seconds(None).unwrap(), 1800);
        assert_eq!(claim_seconds(Some(60)).unwrap(), 60);
        assert_eq!(claim_seconds(Some(86_400)).unwrap(), 86_400);
        assert!(claim_seconds(Some(59)).is_err());
        assert!(claim_seconds(Some(86_401)).is_err());
        assert!(claim_seconds(Some(0)).is_err());
    }

    #[test]
    fn limits() {
        assert_eq!(read_limit(None).unwrap(), 50);
        assert!(read_limit(Some(0)).is_err());
        assert!(read_limit(Some(201)).is_err());
        assert_eq!(wait_limit(None).unwrap(), 20);
        assert!(wait_limit(Some(101)).is_err());
        assert_eq!(wait_seconds(None).unwrap(), 25);
        assert_eq!(wait_seconds(Some(0)).unwrap(), 0);
        assert!(wait_seconds(Some(26)).is_err());
    }

    #[test]
    fn team_channel_names() {
        assert!(team_channel_name("alarms").is_ok());
        assert!(team_channel_name("a").is_ok());
        assert!(team_channel_name(&"a".repeat(40)).is_ok());
        assert!(team_channel_name(&"a".repeat(41)).is_err());
        assert!(team_channel_name("").is_err());
        assert!(team_channel_name("-x").is_err());
        assert!(team_channel_name("Alarms").is_err());
        assert!(team_channel_name("own").is_err());
        assert!(team_channel_name("own-fredrik").is_err());
        assert!(team_channel_name("owner").is_err());
        assert!(team_channel_name("my-own").is_ok());
    }

    #[test]
    fn bounded_text_rules() {
        assert!(bounded_text("", 10, "name", true).is_err());
        assert!(bounded_text("", 10, "topic", false).is_ok());
        assert!(bounded_text(&"ä".repeat(10), 10, "name", true).is_ok());
        assert!(bounded_text(&"ä".repeat(11), 10, "name", true).is_err());
    }

    #[test]
    fn topic_rules() {
        assert!(topic("").is_ok());
        assert!(topic(&"t".repeat(MAX_TOPIC_CHARS)).is_ok());
        assert!(topic(&"t".repeat(MAX_TOPIC_CHARS + 1)).is_err());
        assert!(topic("bad\0topic").is_err());
    }
}
