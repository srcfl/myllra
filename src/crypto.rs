//! Post-Quantum Cryptography (PQC) TLS, CNSA 2.0 at-rest encryption, and optional direct TLS.
//!
//! - Outbound TLS (CLI, outgoing webhooks, OAuth JWKS/introspection, Postgres) and optional inbound
//!   TLS use `rustls` backed by `aws-lc-rs` with `prefer-post-quantum`, which negotiates
//!   `X25519MLKEM768` (NIST FIPS 203 hybrid key exchange) first.
//! - Secret values stored in the database (such as outgoing webhook signing keys) can be encrypted
//!   at rest with AES-256-GCM keyed via HKDF-SHA-512 from `MYLLRA_ENCRYPTION_KEY`.

use std::fs::File;
use std::io::BufReader;
use std::sync::Arc;

use anyhow::{Context, bail};
use aws_lc_rs::aead::{AES_256_GCM, Aad, LessSafeKey, NONCE_LEN, Nonce, UnboundKey};
use aws_lc_rs::hkdf::{HKDF_SHA512, Salt};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use rand::TryRngCore;
use rand::rngs::OsRng;
use rustls::pki_types::{CertificateDer, PrivateKeyDer};
use zeroize::{Zeroize, Zeroizing};

/// Prefix for AES-256-GCM encrypted secrets stored in Postgres.
pub const ENCRYPTED_PREFIX: &str = "enc:v1:";
/// Minimum length for `MYLLRA_ENCRYPTION_KEY`.
pub const MIN_ENCRYPTION_KEY_CHARS: usize = 32;

const HKDF_SALT: &[u8] = b"myller-at-rest-v1";
const HKDF_INFO: &[u8] = b"myller-webhook-secret-v1";

/// Installs `aws-lc-rs` (with `X25519MLKEM768` preferred first) as the process-wide default
/// `rustls` crypto provider. Safe to call multiple times.
pub fn init_pqc_tls() {
    let _ = rustls::crypto::aws_lc_rs::default_provider().install_default();
}

/// Derives and holds an AES-256-GCM key for encrypting secrets at rest.
#[derive(Clone)]
pub struct SecretCipher {
    key: Arc<Zeroizing<[u8; 32]>>,
}

impl std::fmt::Debug for SecretCipher {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("SecretCipher([hidden])")
    }
}

impl SecretCipher {
    /// Derives a 256-bit AES-256-GCM key from the operator-provided passphrase/key via HKDF-SHA-512.
    pub fn from_secret(master: &str) -> anyhow::Result<Self> {
        if master.chars().count() < MIN_ENCRYPTION_KEY_CHARS {
            bail!(
                "MYLLRA_ENCRYPTION_KEY has fewer than {MIN_ENCRYPTION_KEY_CHARS} characters; \
                 use a longer key, such as from `openssl rand -base64 32`"
            );
        }
        let salt = Salt::new(HKDF_SALT_ALG(), HKDF_SALT);
        let prk = salt.extract(master.as_bytes());
        let okm = prk
            .expand(&[HKDF_INFO], KeyLen32)
            .map_err(|_| anyhow::anyhow!("HKDF expand failed"))?;
        let mut raw = Zeroizing::new([0u8; 32]);
        okm.fill(raw.as_mut())
            .map_err(|_| anyhow::anyhow!("HKDF fill failed"))?;
        Ok(Self { key: Arc::new(raw) })
    }

    fn less_safe_key(&self) -> anyhow::Result<LessSafeKey> {
        let unbound = UnboundKey::new(&AES_256_GCM, self.key.as_slice())
            .map_err(|_| anyhow::anyhow!("invalid AES-256-GCM key"))?;
        Ok(LessSafeKey::new(unbound))
    }

    /// Encrypts `plaintext` bound to `aad` and returns `enc:v1:<base64url(nonce || ct_and_tag)>`.
    pub fn encrypt(&self, plaintext: &str, aad: &[u8]) -> anyhow::Result<String> {
        let mut nonce_bytes = [0u8; NONCE_LEN];
        OsRng
            .try_fill_bytes(&mut nonce_bytes)
            .context("OS random source failed while generating AEAD nonce")?;
        let nonce = Nonce::assume_unique_for_key(nonce_bytes);
        let mut in_out = plaintext.as_bytes().to_vec();
        let key = self.less_safe_key()?;
        key.seal_in_place_append_tag(nonce, Aad::from(aad), &mut in_out)
            .map_err(|_| anyhow::anyhow!("AES-256-GCM seal failed"))?;
        let mut combined = Vec::with_capacity(NONCE_LEN + in_out.len());
        combined.extend_from_slice(&nonce_bytes);
        combined.extend_from_slice(&in_out);
        in_out.zeroize();
        let encoded = URL_SAFE_NO_PAD.encode(&combined);
        combined.zeroize();
        Ok(format!("{ENCRYPTED_PREFIX}{encoded}"))
    }

    /// Decrypts an `enc:v1:` ciphertext with `aad`.
    pub fn decrypt_encrypted(&self, stored: &str, aad: &[u8]) -> anyhow::Result<Zeroizing<String>> {
        let encoded = stored
            .strip_prefix(ENCRYPTED_PREFIX)
            .context("ciphertext missing enc:v1: prefix")?;
        let mut bytes = URL_SAFE_NO_PAD
            .decode(encoded)
            .context("invalid base64url in encrypted secret")?;
        if bytes.len() <= NONCE_LEN + AES_256_GCM.tag_len() {
            bytes.zeroize();
            bail!("encrypted secret is truncated");
        }
        let mut nonce_bytes = [0u8; NONCE_LEN];
        nonce_bytes.copy_from_slice(&bytes[..NONCE_LEN]);
        let nonce = Nonce::assume_unique_for_key(nonce_bytes);
        let key = self.less_safe_key()?;
        let pt_len = {
            let ct = &mut bytes[NONCE_LEN..];
            let pt = key
                .open_in_place(nonce, Aad::from(aad), ct)
                .map_err(|_| anyhow::anyhow!("could not decrypt secret (wrong key or AAD)"))?;
            pt.len()
        };
        let mut pt_bytes = bytes[NONCE_LEN..NONCE_LEN + pt_len].to_vec();
        bytes.zeroize();
        let text = String::from_utf8(pt_bytes.clone()).map_err(|err| {
            pt_bytes.zeroize();
            anyhow::anyhow!("decrypted secret is not UTF-8: {err}")
        })?;
        pt_bytes.zeroize();
        Ok(Zeroizing::new(text))
    }
}

/// Unwraps a stored webhook secret, decrypting `enc:v1:` values or returning legacy `myllra_wh_`
/// secrets as-is.
pub fn open_webhook_secret(
    cipher: Option<&SecretCipher>,
    stored: &str,
    aad: &[u8],
) -> anyhow::Result<Zeroizing<String>> {
    if stored.starts_with(ENCRYPTED_PREFIX) {
        let cipher = cipher.context(
            "database holds an encrypted webhook secret, but MYLLRA_ENCRYPTION_KEY is not set",
        )?;
        return cipher.decrypt_encrypted(stored, aad);
    }
    Ok(Zeroizing::new(stored.to_owned()))
}

#[allow(non_snake_case)]
fn HKDF_SALT_ALG() -> aws_lc_rs::hkdf::Algorithm {
    HKDF_SHA512
}

struct KeyLen32;

impl aws_lc_rs::hkdf::KeyType for KeyLen32 {
    fn len(&self) -> usize {
        32
    }
}

/// Loads a PEM certificate chain and private key into a `tokio_rustls::TlsAcceptor` backed by the
/// `aws-lc-rs` PQC crypto provider (`X25519MLKEM768` preferred first).
pub fn load_tls_acceptor(
    cert_path: &str,
    key_path: &str,
    tls13_only: bool,
) -> anyhow::Result<tokio_rustls::TlsAcceptor> {
    init_pqc_tls();
    let cert_file = File::open(cert_path)
        .with_context(|| format!("could not open TLS certificate {cert_path:?}"))?;
    let certs: Vec<CertificateDer<'static>> = rustls_pemfile::certs(&mut BufReader::new(cert_file))
        .collect::<Result<Vec<_>, _>>()
        .with_context(|| format!("could not parse TLS certificates from {cert_path:?}"))?;
    if certs.is_empty() {
        bail!("no certificates found in {cert_path:?}");
    }
    let key_file = File::open(key_path)
        .with_context(|| format!("could not open TLS private key {key_path:?}"))?;
    let key: PrivateKeyDer<'static> = rustls_pemfile::private_key(&mut BufReader::new(key_file))
        .with_context(|| format!("could not parse TLS private key from {key_path:?}"))?
        .with_context(|| format!("no private key found in {key_path:?}"))?;

    let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
    let builder = if tls13_only {
        rustls::ServerConfig::builder_with_provider(provider)
            .with_protocol_versions(&[&rustls::version::TLS13])
            .context("could not enable TLS 1.3")?
    } else {
        rustls::ServerConfig::builder_with_provider(provider)
            .with_safe_default_protocol_versions()
            .context("could not enable default TLS versions")?
    };
    let mut config = builder
        .with_no_client_auth()
        .with_single_cert(certs, key)
        .context("TLS certificate and private key do not match")?;
    config.alpn_protocols = vec![b"h2".to_vec(), b"http/1.1".to_vec()];
    Ok(tokio_rustls::TlsAcceptor::from(Arc::new(config)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pqc_provider_prefers_x25519_mlkem768_first() {
        init_pqc_tls();
        let provider = rustls::crypto::aws_lc_rs::default_provider();
        assert_eq!(
            provider.kx_groups[0].name(),
            rustls::NamedGroup::X25519MLKEM768
        );
    }

    #[test]
    fn secret_cipher_round_trip_and_tamper_checks() {
        let key = "a".repeat(32);
        let cipher = SecretCipher::from_secret(&key).unwrap();
        let aad = b"webhook:1:default";
        let ct = cipher.encrypt("myllra_wh_supersecret", aad).unwrap();
        assert!(ct.starts_with(ENCRYPTED_PREFIX));
        assert!(!ct.contains("supersecret"));

        let pt = open_webhook_secret(Some(&cipher), &ct, aad).unwrap();
        assert_eq!(pt.as_str(), "myllra_wh_supersecret");

        // Wrong AAD fails.
        assert!(open_webhook_secret(Some(&cipher), &ct, b"webhook:2:default").is_err());

        // Wrong key fails.
        let other = SecretCipher::from_secret(&"b".repeat(32)).unwrap();
        assert!(open_webhook_secret(Some(&other), &ct, aad).is_err());

        // Tampered ciphertext fails.
        let mut tampered = ct.clone();
        let last = if tampered.ends_with('A') { 'B' } else { 'A' };
        tampered.pop();
        tampered.push(last);
        assert!(open_webhook_secret(Some(&cipher), &tampered, aad).is_err());

        // Missing cipher fails on encrypted secret, passes on legacy plaintext.
        assert!(open_webhook_secret(None, &ct, aad).is_err());
        let legacy = open_webhook_secret(None, "myllra_wh_legacy", aad).unwrap();
        assert_eq!(legacy.as_str(), "myllra_wh_legacy");
    }

    #[test]
    fn short_encryption_key_is_rejected() {
        assert!(SecretCipher::from_secret("too-short").is_err());
    }
}
