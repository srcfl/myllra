//! The oracle for the Go port of the server leaves: it reads cases, one JSON object per line on
//! stdin ({"pkg", "fn", "args"}), runs each through the Rust build's own function, and writes
//! one line per case ({"pkg", "fn", "args", "out"}). Built with the project's toolchain
//! (rust-toolchain.toml) and crate versions. Its "chars" case writes the runs of chars that
//! char::is_alphanumeric, is_whitespace and is_control accept, which mentions/alphanumeric.go is
//! generated from. Its "tls.load" case loads a certificate and key from files, which cases.py
//! does not hold; the texts in crypto's tls_test.go come from it, run on the files that test
//! writes.
//!
//! To write the golden files again, from internal/rules/testdata:
//!
//! ```sh
//! export CARGO_TARGET_DIR=$HOME/.cache/myllra-leaves-oracle   # keep target/ out of the repo
//! cp ../../../Cargo.lock leaves-oracle/   # the project's pins (the copy is not committed)
//! cargo build --manifest-path leaves-oracle/Cargo.toml
//! python3 leaves-oracle/cases.py | $CARGO_TARGET_DIR/debug/leaves-oracle > /tmp/golden.jsonl
//! python3 leaves-oracle/split.py /tmp/golden.jsonl ../..
//! echo '{"pkg":"","fn":"chars","args":[]}' | $CARGO_TARGET_DIR/debug/leaves-oracle \
//!   | python3 leaves-oracle/gen_alphanumeric.py > ../../mentions/alphanumeric.go
//! ```

use std::io::{BufRead, Write};

use myllra::crypto::{SecretCipher, load_tls_acceptor, open_webhook_secret};
use myllra::server::error::ApiError;
use myllra::server::{incoming, mentions, rules, secrets, tokens};
use serde_json::{Value, json};

fn main() {
    let mut out = std::io::stdout().lock();
    for line in std::io::stdin().lock().lines() {
        let line = line.unwrap();
        if line.trim().is_empty() {
            continue;
        }
        let mut case: Value = serde_json::from_str(&line).unwrap();
        let answer = run(case["fn"].as_str().unwrap(), &case["args"]);
        case["out"] = answer;
        writeln!(out, "{case}").unwrap();
    }
}

fn run(name: &str, a: &Value) -> Value {
    match name {
        "chars" => json!([
            runs("alphanumeric", char::is_alphanumeric),
            runs("whitespace", char::is_whitespace),
            runs("control", char::is_control),
        ]),

        "mentions.parse" => json!(mentions::parse(&s(&a[0]))),
        "mentions.is_handle" => json!(mentions::is_handle(&s(&a[0]))),

        "rules.text" => unit(rules::text(&s(&a[0]))),
        "rules.no_nul" => unit(rules::no_nul(&s(&a[0]), &s(&a[1]))),
        "rules.replace_nul" => json!(rules::replace_nul(s(&a[0]))),
        "rules.cut" => json!(rules::cut(s(&a[0]))),
        "rules.client_id" => value(rules::client_id(opt(&a[0]))),
        "rules.hook_key" => value(rules::hook_key(opt(&a[0]))),
        "rules.session" => value(rules::session(a[0].as_str())),
        "rules.claim_seconds" => value(rules::claim_seconds(u32_opt(&a[0]))),
        "rules.read_limit" => value(rules::read_limit(u32_opt(&a[0]))),
        "rules.wait_limit" => value(rules::wait_limit(u32_opt(&a[0]))),
        "rules.wait_seconds" => value(rules::wait_seconds(a[0].as_u64())),
        "rules.team_channel_name" => unit(rules::team_channel_name(&s(&a[0]))),
        "rules.skill_name" => unit(rules::skill_name(&s(&a[0]))),
        "rules.handle" => unit(rules::handle(&s(&a[0]), &s(&a[1]))),
        "rules.topic" => unit(rules::topic(&s(&a[0]))),
        "rules.bounded_text" => unit(rules::bounded_text(
            &s(&a[0]),
            a[1].as_u64().unwrap() as usize,
            &s(&a[2]),
            a[3].as_bool().unwrap(),
        )),

        "secrets.find" => json!(
            secrets::find(&s(&a[0]))
                .iter()
                .map(|f| json!([f.start, f.end, f.shape]))
                .collect::<Vec<_>>()
        ),
        "secrets.mask" => json!(secrets::mask(&s(&a[0]))),

        // The body is text, or {"hex": "..."} for bytes that are not UTF-8.
        "incoming.parse" => {
            let body = match a[0].as_str() {
                Some(text) => text.as_bytes().to_vec(),
                None => hex(a[0]["hex"].as_str().unwrap()),
            };
            match incoming::parse(&body, opt(&a[1])) {
                Ok(got) => json!({"ok": {"text": got.text, "key": got.key}}),
                Err(e) => err(e),
            }
        }

        "tokens.hash" => json!(lower_hex(&tokens::hash(&s(&a[0])))),
        "tokens.hash_512" => json!(lower_hex(&tokens::hash_512(&s(&a[0])))),

        "crypto.from_secret" => match SecretCipher::from_secret(&s(&a[0])) {
            Ok(_) => json!({"ok": true}),
            Err(e) => json!({"err": format!("{e:#}")}),
        },
        // What the Rust build writes for (master, plaintext, aad); the Go build must read it.
        "crypto.encrypt" => {
            let cipher = SecretCipher::from_secret(&s(&a[0])).unwrap();
            json!(cipher.encrypt(&s(&a[1]), s(&a[2]).as_bytes()).unwrap())
        }
        // open_webhook_secret(cipher from master or none, stored, aad).
        "crypto.open" => {
            let cipher = opt(&a[0]).map(|m| SecretCipher::from_secret(&m).unwrap());
            match open_webhook_secret(cipher.as_ref(), &s(&a[1]), s(&a[2]).as_bytes()) {
                Ok(plain) => json!({"ok": plain.as_str()}),
                Err(e) => json!({"err": format!("{e:#}")}),
            }
        }

        // load_tls_acceptor(cert path, key path, TLS 1.3 only), as myllra serve prints its error.
        "tls.load" => match load_tls_acceptor(&s(&a[0]), &s(&a[1]), a[2].as_bool().unwrap()) {
            Ok(_) => json!({"ok": null}),
            Err(e) => json!({"err": format!("{e:#}")}),
        },

        other => panic!("no such case: {other}"),
    }
}

fn s(v: &Value) -> String {
    v.as_str().expect("a string").to_owned()
}

fn opt(v: &Value) -> Option<String> {
    v.as_str().map(str::to_owned)
}

fn u32_opt(v: &Value) -> Option<u32> {
    v.as_u64().map(|n| u32::try_from(n).unwrap())
}

fn hex(text: &str) -> Vec<u8> {
    (0..text.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&text[i..i + 2], 16).unwrap())
        .collect()
}

fn lower_hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

fn err(e: ApiError) -> Value {
    json!({"err": {"status": e.status.as_u16(), "code": e.code, "message": e.message}})
}

fn unit(r: Result<(), ApiError>) -> Value {
    match r {
        Ok(()) => json!({"ok": null}),
        Err(e) => err(e),
    }
}

fn value<T: Into<Value>>(r: Result<T, ApiError>) -> Value {
    match r {
        Ok(v) => json!({"ok": Into::<Value>::into(v)}),
        Err(e) => err(e),
    }
}

fn runs(name: &str, accepts: impl Fn(char) -> bool) -> Value {
    let mut out = Vec::new();
    let mut start = None;
    for cp in 0..=0x11_0000u32 {
        let hit = char::from_u32(cp).is_some_and(&accepts);
        match (hit, start) {
            (true, None) => start = Some(cp),
            (false, Some(first)) => {
                out.push(json!([first, cp - 1]));
                start = None;
            }
            _ => {}
        }
    }
    json!({"name": name, "ranges": out})
}
