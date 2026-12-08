//! The guard against keys and passwords in message text. SPEC.md, "Messages", lists the shapes.
//!
//! A post that holds one is refused; a hook post has it masked, because an alarm must not be lost.

/// What a hook post's secret is replaced with.
pub const MASK: &str = "[secret removed]";

/// Prefixes of tokens that services hand out. Each counts only when at least
/// [`MIN_TOKEN_TAIL`] token characters follow it and no letter or digit comes right before it,
/// so prose that names the format, such as "keys start with myllra_sk_", passes.
const PREFIXES: [&str; 29] = [
    "myllra_sk_",
    "myllra_in_",
    "myllra_wh_",
    "myllra_link_",
    // The same keys from before the rename, still valid.
    "myller_sk_",
    "myller_in_",
    "myller_wh_",
    "sk-ant-",
    "sk-proj-",
    "sk-svcacct-",
    "sk-admin-",
    "xai-",
    "ghp_",
    "github_pat_",
    "gho_",
    "ghs_",
    "ghu_",
    "ghr_",
    "sk_live_",
    "rk_live_",
    "xoxb-",
    "xoxp-",
    "xapp-",
    "xoxe-",
    "sbp_",
    "hf_",
    "npm_",
    "pypi-",
    "gsk_",
];

pub const MIN_TOKEN_TAIL: usize = 16;

const AWS_PREFIX: &str = "AKIA";
const AWS_STS_PREFIX: &str = "ASIA";
const AWS_TAIL: usize = 16;
const GOOGLE_PREFIX: &str = "AIza";
const GOOGLE_TAIL: usize = 35;
const DB_SCHEMES: [&str; 7] = [
    "postgres://",
    "postgresql://",
    "mysql://",
    "redis://",
    "rediss://",
    "mongodb://",
    "mongodb+srv://",
];
const PEM_BEGIN: &str = "-----BEGIN ";
const PEM_DASHES: &str = "-----";
/// The longest label between `-----BEGIN ` and `PRIVATE KEY-----` worth looking at.
const PEM_MAX_LABEL: usize = 40;

/// One secret found in a text: its byte range and the name of its shape.
#[derive(Clone, PartialEq, Eq)]
pub struct Found {
    pub start: usize,
    pub end: usize,
    /// Safe to show: names the kind of secret, never the secret.
    pub shape: &'static str,
}

/// Leaves out the range on purpose, so a `Found` in a log line cannot point at the secret.
impl std::fmt::Debug for Found {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "Found({})", self.shape)
    }
}

/// The shape of the first secret in the text, if there is one.
pub fn first_shape(text: &str) -> Option<&'static str> {
    find(text).first().map(|f| f.shape)
}

/// The text with each secret replaced by [`MASK`].
pub fn mask(text: &str) -> String {
    let found = find(text);
    if found.is_empty() {
        return text.to_owned();
    }
    let mut out = String::with_capacity(text.len());
    let mut at = 0;
    for f in found {
        out.push_str(&text[at..f.start]);
        out.push_str(MASK);
        at = f.end;
    }
    out.push_str(&text[at..]);
    out
}

/// Every secret in the text, in order, without overlaps.
pub fn find(text: &str) -> Vec<Found> {
    let bytes = text.as_bytes();
    let mut found = Vec::new();
    let mut i = 0;
    while i < bytes.len() {
        match match_at(text, i) {
            Some(f) => {
                i = f.end;
                found.push(f);
            }
            None => i += 1,
        }
    }
    found
}

fn match_at(text: &str, i: usize) -> Option<Found> {
    let bytes = text.as_bytes();
    let rest = &bytes[i..];
    let starts_word = i == 0 || !bytes[i - 1].is_ascii_alphanumeric();

    if starts_word {
        for prefix in PREFIXES {
            if rest.starts_with(prefix.as_bytes()) {
                let tail = rest[prefix.len()..]
                    .iter()
                    .take_while(|b| is_token_byte(**b))
                    .count();
                if tail >= MIN_TOKEN_TAIL {
                    return Some(Found {
                        start: i,
                        end: i + prefix.len() + tail,
                        shape: prefix,
                    });
                }
            }
        }
        for (prefix, shape) in [
            (AWS_PREFIX, "AWS access key id (AKIA...)"),
            (AWS_STS_PREFIX, "AWS STS access key id (ASIA...)"),
        ] {
            if rest.starts_with(prefix.as_bytes()) {
                let tail = &rest[prefix.len()..];
                if tail.len() >= AWS_TAIL
                    && tail[..AWS_TAIL]
                        .iter()
                        .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit())
                {
                    return Some(Found {
                        start: i,
                        end: i + prefix.len() + AWS_TAIL,
                        shape,
                    });
                }
            }
        }
        if rest.starts_with(GOOGLE_PREFIX.as_bytes()) {
            let tail = rest[GOOGLE_PREFIX.len()..]
                .iter()
                .take_while(|b| is_token_byte(**b))
                .count();
            if tail >= GOOGLE_TAIL {
                return Some(Found {
                    start: i,
                    end: i + GOOGLE_PREFIX.len() + tail,
                    shape: "Google API key (AIza...)",
                });
            }
        }
        for scheme in DB_SCHEMES {
            if rest.starts_with(scheme.as_bytes())
                && let Some(end) = match_db_url_password(&text[i..], scheme.len())
            {
                return Some(Found {
                    start: i,
                    end: i + end,
                    shape: "database URL with password",
                });
            }
        }
    }

    if rest.starts_with(PEM_BEGIN.as_bytes()) {
        let after = i + PEM_BEGIN.len();
        let close = text[after..].find(PEM_DASHES)?;
        let label = &text[after..after + close];
        let is_key_label = close <= PEM_MAX_LABEL
            && label.ends_with("PRIVATE KEY")
            && label
                .bytes()
                .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit() || b == b' ');
        if is_key_label {
            let header_end = after + close + PEM_DASHES.len();
            let footer = format!("-----END {label}-----");
            let end = text[header_end..]
                .find(&footer)
                .map_or(text.len(), |at| header_end + at + footer.len());
            return Some(Found {
                start: i,
                end,
                shape: "PEM private key",
            });
        }
    }
    None
}

fn is_token_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_' || b == b'-'
}

/// Returns the byte length of the `scheme://user:pass@host...` token if it holds a non-empty,
/// non-redacted password before `@` in the authority.
fn match_db_url_password(slice: &str, scheme_len: usize) -> Option<usize> {
    let url_end = slice
        .find(|c: char| c.is_whitespace() || matches!(c, '"' | '\'' | '<' | '>' | ')' | ']'))
        .unwrap_or(slice.len());
    let candidate = &slice[..url_end];
    let after_scheme = &candidate[scheme_len..];
    let authority_end = after_scheme
        .find(['/', '?', '#'])
        .unwrap_or(after_scheme.len());
    let authority = &after_scheme[..authority_end];
    let at = authority.rfind('@')?;
    let user_info = &authority[..at];
    let colon = user_info.find(':')?;
    let pass = &user_info[colon + 1..];
    if pass.is_empty() || pass.chars().all(|c| c == '*') {
        return None;
    }
    Some(url_end)
}

#[cfg(test)]
mod tests {
    use super::*;

    const TAIL: &str = "AbCdEfGhIjKlMnOp0123";

    #[test]
    fn each_prefix_is_found() {
        for prefix in PREFIXES {
            let text = format!("here: {prefix}{TAIL} done");
            assert_eq!(first_shape(&text), Some(prefix), "{prefix}");
        }
    }

    #[test]
    fn a_prefix_alone_or_with_a_short_tail_passes() {
        assert_eq!(
            first_shape("keys start with myllra_sk_ and then 43 chars"),
            None
        );
        assert_eq!(first_shape("ghp_short"), None);
        assert_eq!(first_shape(&format!("ghp_{}", "a".repeat(15))), None);
        assert!(first_shape(&format!("ghp_{}", "a".repeat(16))).is_some());
    }

    #[test]
    fn a_prefix_inside_a_word_passes() {
        assert_eq!(first_shape(&format!("task-ant-{TAIL}")), None);
        assert_eq!(first_shape(&format!("xghp_{TAIL}")), None);
        assert!(first_shape(&format!("KEY=myllra_sk_{TAIL}")).is_some());
        assert_eq!(
            first_shape(&format!("myllra_link_{TAIL}")),
            Some("myllra_link_")
        );
        assert!(first_shape(&format!("KEY=myller_sk_{TAIL}")).is_some());
        assert!(first_shape(&format!("\"ghp_{TAIL}\"")).is_some());
    }

    #[test]
    fn real_looking_keys() {
        assert!(first_shape("sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789").is_some());
        assert!(first_shape("token github_pat_11ABCDEFG0123456789_abcdefghijklmnop").is_some());
        assert!(first_shape("xoxb-1234567890-1234567890123-AbCdEfGhIjKl").is_some());
        assert!(first_shape("xoxp-1234567890-1234567890123").is_some());
    }

    #[test]
    fn aws_access_key_id() {
        assert_eq!(
            first_shape("id AKIAIOSFODNN7EXAMPLE here"),
            Some("AWS access key id (AKIA...)")
        );
        assert_eq!(first_shape("AKIA short"), None);
        assert_eq!(first_shape("AKIAiosfodnn7example"), None);
        assert_eq!(first_shape("XAKIAIOSFODNN7EXAMPLE"), None);
    }

    #[test]
    fn pem_private_key_headers() {
        for label in [
            "PRIVATE KEY",
            "RSA PRIVATE KEY",
            "OPENSSH PRIVATE KEY",
            "EC PRIVATE KEY",
            "ENCRYPTED PRIVATE KEY",
        ] {
            let text = format!("-----BEGIN {label}-----\nMIIabc\n-----END {label}-----");
            assert_eq!(first_shape(&text), Some("PEM private key"), "{label}");
        }
        assert_eq!(first_shape("-----BEGIN CERTIFICATE-----\nMIIabc"), None);
        assert_eq!(first_shape("-----BEGIN PUBLIC KEY-----"), None);
    }

    #[test]
    fn clean_text_passes() {
        assert_eq!(first_shape("Disk on db-1 is 91 % full. @fredrik"), None);
        assert_eq!(first_shape("postgres://myllra:***@db:5432/myllra"), None);
        assert_eq!(first_shape("postgres://myllra@db:5432/myllra"), None);
        assert_eq!(first_shape(""), None);
    }

    #[test]
    fn modern_ai_cloud_and_db_secrets_are_found() {
        assert_eq!(
            first_shape("key AIzaSyA1234567890_abcdefghijklmnopqrstu here"),
            Some("Google API key (AIza...)")
        );
        assert_eq!(
            first_shape("sts ASIAIOSFODNN7EXAMPLE"),
            Some("AWS STS access key id (ASIA...)")
        );
        assert_eq!(first_shape("xai-1234567890abcdefghij"), Some("xai-"));
        assert_eq!(
            first_shape("sk_live_51AbCdEfGhIjKlMnOpQr"),
            Some("sk_live_")
        );
        assert_eq!(
            first_shape("DATABASE_URL=postgres://user:supersecret@db.internal:5432/app"),
            Some("database URL with password")
        );
        assert_eq!(
            mask("connect redis://default:topsecret123@redis:6379/0 now"),
            "connect [secret removed] now"
        );
    }

    #[test]
    fn mask_replaces_only_the_secret() {
        let text = format!("before ghp_{TAIL} after");
        assert_eq!(mask(&text), "before [secret removed] after");
    }

    #[test]
    fn mask_replaces_every_secret() {
        let text = format!("a myllra_in_{TAIL} b AKIAIOSFODNN7EXAMPLE c");
        assert_eq!(mask(&text), "a [secret removed] b [secret removed] c");
    }

    #[test]
    fn mask_takes_the_whole_pem_block() {
        let text =
            "x\n-----BEGIN RSA PRIVATE KEY-----\nMIIabc\ndef\n-----END RSA PRIVATE KEY-----\ny";
        assert_eq!(mask(text), "x\n[secret removed]\ny");
    }

    #[test]
    fn mask_takes_a_pem_block_without_footer_to_the_end() {
        let text = "x\n-----BEGIN PRIVATE KEY-----\nMIIabc\ndef";
        assert_eq!(mask(text), "x\n[secret removed]");
    }

    #[test]
    fn mask_leaves_clean_text_alone() {
        assert_eq!(mask("nothing here ünïcode"), "nothing here ünïcode");
    }

    #[test]
    fn debug_shows_the_shape_only() {
        let found = find(&format!("ghp_{TAIL}"));
        let shown = format!("{found:?}");
        assert!(!shown.contains(TAIL));
    }
}
