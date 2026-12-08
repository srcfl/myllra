//! Agent keys and hook tokens: made from the OS random source, kept only as SHA-256.

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use rand::TryRngCore;
use rand::rngs::OsRng;
use sha2::{Digest, Sha256, Sha512};
use zeroize::Zeroize;

use crate::api::{AGENT_KEY_PREFIX, HOOK_TOKEN_PREFIX, WEBHOOK_SECRET_PREFIX};

/// How many characters of a key the server keeps in the clear, to tell keys apart.
pub const KEY_PREFIX_CHARS: usize = 14;

/// A new secret, shown to its owner once. Its `Debug` hides the value, so it cannot reach a log,
/// and its memory is zeroized when dropped.
pub struct Secret {
    pub value: String,
    pub hash: [u8; 32],
}

impl Drop for Secret {
    fn drop(&mut self) {
        self.value.zeroize();
        self.hash.zeroize();
    }
}

impl std::fmt::Debug for Secret {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Secret([hidden])")
    }
}

impl Secret {
    /// The first characters of the value, safe to store and show.
    pub fn prefix(&self) -> String {
        self.value.chars().take(KEY_PREFIX_CHARS).collect()
    }
}

/// A new agent key: `myllra_sk_` and 32 random bytes in URL-safe base64 without padding.
pub fn new_agent_key() -> Result<Secret, rand::rand_core::OsError> {
    new_secret(AGENT_KEY_PREFIX)
}

/// A new hook token: `myllra_in_` and 32 random bytes in URL-safe base64 without padding.
pub fn new_hook_token() -> Result<Secret, rand::rand_core::OsError> {
    new_secret(HOOK_TOKEN_PREFIX)
}

/// A new webhook secret: `myllra_wh_` and 32 random bytes in URL-safe base64 without padding.
/// Unlike keys and tokens it is kept whole, since it signs each post.
pub fn new_webhook_secret() -> Result<Secret, rand::rand_core::OsError> {
    new_secret(WEBHOOK_SECRET_PREFIX)
}

/// A guarded lease proof. Only the worker supervisor holds the value.
pub fn new_lease_proof() -> Result<Secret, rand::rand_core::OsError> {
    new_secret("")
}

fn new_secret(prefix: &str) -> Result<Secret, rand::rand_core::OsError> {
    let mut bytes = [0u8; 32];
    OsRng.try_fill_bytes(&mut bytes)?;
    let value = format!("{prefix}{}", URL_SAFE_NO_PAD.encode(bytes));
    let hash = hash(&value);
    Ok(Secret { value, hash })
}

/// The SHA-256 of a key or token, as the database keeps it.
pub fn hash(value: &str) -> [u8; 32] {
    Sha256::digest(value.as_bytes()).into()
}

/// The CNSA 2.0 SHA-512 digest of a token, giving 256 bits of post-quantum collision/preimage
/// resistance for constant-time admin token comparisons.
pub fn hash_512(value: &str) -> [u8; 64] {
    Sha512::digest(value.as_bytes()).into()
}

/// Random bytes for things that are not secrets but must not repeat, in URL-safe base64.
pub fn random_label(bytes: usize) -> Result<String, rand::rand_core::OsError> {
    let mut buf = vec![0u8; bytes];
    OsRng.try_fill_bytes(&mut buf)?;
    Ok(URL_SAFE_NO_PAD.encode(buf))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn agent_key_has_prefix_and_43_characters_of_base64() {
        let key = new_agent_key().unwrap();
        assert!(key.value.starts_with("myllra_sk_"));
        let body = &key.value["myllra_sk_".len()..];
        assert_eq!(body.len(), 43);
        assert!(
            body.chars()
                .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_')
        );
        assert_eq!(key.hash, hash(&key.value));
        assert_eq!(key.prefix().len(), 14);
        assert!(key.value.starts_with(&key.prefix()));
    }

    #[test]
    fn hook_token_has_its_own_prefix() {
        let token = new_hook_token().unwrap();
        assert!(token.value.starts_with("myllra_in_"));
        assert_eq!(token.value.len(), "myllra_in_".len() + 43);
    }

    #[test]
    fn webhook_secret_has_its_own_prefix() {
        let secret = new_webhook_secret().unwrap();
        assert!(secret.value.starts_with("myllra_wh_"));
        assert_eq!(secret.value.len(), "myllra_wh_".len() + 43);
    }

    #[test]
    fn two_keys_differ() {
        assert_ne!(
            new_agent_key().unwrap().value,
            new_agent_key().unwrap().value
        );
    }

    #[test]
    fn hash_is_sha256() {
        // SHA-256 of "abc", from FIPS 180-2.
        let expected = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad";
        let got: String = hash("abc").iter().map(|b| format!("{b:02x}")).collect();
        assert_eq!(got, expected);
    }

    #[test]
    fn debug_hides_the_value() {
        let key = new_agent_key().unwrap();
        let shown = format!("{key:?}");
        assert!(!shown.contains(&key.value));
        assert!(!shown.contains("myllra_sk_"));
    }
}
