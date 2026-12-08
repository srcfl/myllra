//! The serde oracle for jsonx's reader: it reads cases (JSON on stdin) and writes each back with
//! what serde_json::from_slice, serde_json::from_value or axum's Query pipeline
//! (serde_path_to_error over serde_urlencoded over form_urlencoded) made of it, built with the
//! project's toolchain (rust-toolchain.toml) and crate versions. Its "escapes" mode writes the
//! chars that str's Debug writes as \u{…}, which rustcompat/escapes.go is generated from.
//!
//! The Rust types here are mirrored field for field in jsonx's decode_test.go; the request types
//! are src/api.rs itself. To write the golden files again, from internal/jsonx/testdata:
//!
//! ```sh
//! export CARGO_TARGET_DIR=$HOME/.cache/myllra-serde-oracle   # keep target/ out of the repo
//! cargo +1.95.0 build --manifest-path serde-oracle/Cargo.toml
//! python3 serde-oracle/cases.py | $CARGO_TARGET_DIR/debug/serde-oracle > /tmp/golden.json
//! python3 serde-oracle/split.py /tmp/golden.json serde_golden.json ../../api/testdata/serde_golden.json
//! $CARGO_TARGET_DIR/debug/serde-oracle escapes > ../../rustcompat/testdata/rust_debug_escapes.json
//! python3 serde-oracle/gen_escapes.py ../../rustcompat/testdata/rust_debug_escapes.json ../../rustcompat/escapes.go
//! ```

use std::collections::BTreeMap;
use std::io::Read;

use chrono::{DateTime, Utc};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Value;

#[path = "../../../../../src/api.rs"]
#[allow(dead_code)]
mod api;

#[derive(Serialize, Deserialize)]
struct Inner {
    b: String,
    a: i64,
}

fn yes() -> bool {
    true
}

#[derive(Serialize, Deserialize)]
struct Sample {
    text: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    reply_to: Option<i64>,
    #[serde(default)]
    ask: bool,
    #[serde(default)]
    tags: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    inner: Option<Inner>,
    #[serde(default)]
    counts: BTreeMap<String, u32>,
    #[serde(default = "yes")]
    flag: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    at: Option<DateTime<Utc>>,
}

#[derive(Serialize, Deserialize)]
struct Numbers {
    #[serde(default)]
    i8: i8,
    #[serde(default)]
    i16: i16,
    #[serde(default)]
    i32: i32,
    #[serde(default)]
    i64: i64,
    #[serde(default)]
    u8: u8,
    #[serde(default)]
    u16: u16,
    #[serde(default)]
    u32: u32,
    #[serde(default)]
    u64: u64,
    #[serde(default)]
    f64: f64,
}

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct Strict {
    name: String,
    #[serde(default)]
    n: Option<u32>,
}

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct Lone {}

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct Three {
    a: Option<i64>,
    b: Option<i64>,
    c: Option<i64>,
}

#[derive(Serialize, Deserialize)]
struct One {
    x: i64,
}

#[derive(Serialize, Deserialize)]
struct Times {
    at: DateTime<Utc>,
}

#[derive(Serialize, Deserialize)]
struct Page {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    size: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    page: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    q: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    on: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    n: Option<i8>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    f: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    at: Option<DateTime<Utc>>,
}

#[derive(Serialize, Deserialize)]
struct Route {
    to: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    intent: Option<String>,
}

#[derive(Serialize, Deserialize)]
struct Plain {
    name: String,
    #[serde(default)]
    count: i32,
    #[serde(default)]
    flag: bool,
    #[serde(default)]
    tags: Vec<String>,
}

/// An enum of unit variants that reads any other name as Unknown, as api.rs's enums do.
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
enum Kind {
    Open,
    Closed,
    #[serde(other)]
    Unknown,
}

/// An enum of unit variants that refuses any other name.
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
enum Pick {
    A,
    B,
}

#[derive(Serialize, Deserialize)]
struct Tagged {
    kind: Kind,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pick: Option<Pick>,
}

#[derive(Deserialize)]
struct Case {
    mode: String,
    target: String,
    #[serde(default)]
    input: Option<String>,
    #[serde(default)]
    hex: Option<String>,
}

#[derive(Serialize)]
struct Answer {
    mode: String,
    target: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    input: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    hex: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    ok: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    err: Option<String>,
}

fn bytes_of(case: &Case) -> Vec<u8> {
    if let Some(hex) = &case.hex {
        (0..hex.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
            .collect()
    } else {
        case.input.clone().unwrap_or_default().into_bytes()
    }
}

fn run<T: DeserializeOwned + Serialize>(mode: &str, input: &[u8]) -> Result<String, String> {
    let value: Result<T, String> = match mode {
        "slice" => serde_json::from_slice(input).map_err(|e| e.to_string()),
        "value" => {
            let v: Value = serde_json::from_slice(input).expect("a value case holds JSON");
            serde_json::from_value(v).map_err(|e| e.to_string())
        }
        "query" => serde_path_to_error::deserialize(serde_urlencoded::Deserializer::new(
            form_urlencoded::parse(input),
        ))
        .map_err(|e| e.to_string()),
        other => panic!("mode {other}"),
    };
    value.map(|v| serde_json::to_string(&v).unwrap())
}

macro_rules! dispatch {
    ($target:expr, $mode:expr, $input:expr; $($name:ident => $ty:ty),* $(,)?) => {
        match $target {
            $(stringify!($name) => run::<$ty>($mode, $input),)*
            other => panic!("target {other}"),
        }
    };
}

/// Prints the runs of chars, first and last, that str's Debug writes as \u{…}, inside a string
/// and at its start.
fn escapes() {
    let mut out: Vec<(String, u32, u32)> = Vec::new();
    for (place, prefix) in [("inside", "a"), ("start", "")] {
        let mut start: Option<u32> = None;
        for cp in 0..=0x11_0000u32 {
            let escaped = char::from_u32(cp)
                .map(|c| format!("{:?}", format!("{prefix}{c}")).contains("\\u{"))
                .unwrap_or(false);
            match (escaped, start) {
                (true, None) => start = Some(cp),
                (false, Some(s)) => {
                    out.push((place.to_string(), s, cp - 1));
                    start = None;
                }
                _ => {}
            }
        }
    }
    println!("{}", serde_json::to_string(&out).unwrap());
}

fn main() {
    if std::env::args().nth(1).as_deref() == Some("escapes") {
        return escapes();
    }
    let mut raw = String::new();
    std::io::stdin().read_to_string(&mut raw).unwrap();
    let cases: Vec<Case> = serde_json::from_str(&raw).unwrap();
    let mut out = Vec::new();
    for case in cases {
        let input = bytes_of(&case);
        let result = dispatch!(case.target.as_str(), case.mode.as_str(), &input;
            Sample => Sample, Inner => Inner, Numbers => Numbers, Strict => Strict, Lone => Lone,
            Three => Three, One => One, Times => Times, Page => Page, Route => Route,
            Plain => Plain, Value => Value, VecI64 => Vec<i64>, OptI64 => Option<i64>,
            String => String, MapValue => BTreeMap<String, Value>, Bool => bool, F64 => f64,
            U8 => u8, Tagged => Tagged,
            PostRequest => api::PostRequest, AckRequest => api::AckRequest,
            ClaimRequest => api::ClaimRequest, DoneRequest => api::DoneRequest,
            CreateChannelRequest => api::CreateChannelRequest,
            UpdateChannelRequest => api::UpdateChannelRequest,
            CreateHookRequest => api::CreateHookRequest,
            CreatePersonRequest => api::CreatePersonRequest,
            CreateOwnedAgentRequest => api::CreateOwnedAgentRequest,
            CreateAgentRequest => api::CreateAgentRequest,
            SetScopesRequest => api::SetScopesRequest, CreateKeyRequest => api::CreateKeyRequest,
            TakeLeaseRequest => api::TakeLeaseRequest, SetSkillRequest => api::SetSkillRequest,
            UpdateAgentProfileRequest => api::UpdateAgentProfileRequest,
            SetDefaultAgentRequest => api::SetDefaultAgentRequest,
            MergePersonRequest => api::MergePersonRequest,
            CreateWebhookRequest => api::CreateWebhookRequest,
            CreatePartnerRequest => api::CreatePartnerRequest,
            PartnerAllowlist => api::PartnerAllowlist,
            UpdatePartnerSideRequest => api::UpdatePartnerSideRequest,
            GateReleaseRequest => api::GateReleaseRequest, GateMaskRequest => api::GateMaskRequest,
            GateStopRequest => api::GateStopRequest,
            ReadQuery => api::ReadQuery, WaitQuery => api::WaitQuery,
            StreamQuery => api::StreamQuery, OpenQuery => api::OpenQuery,
            WhoQuery => api::WhoQuery, LeasesQuery => api::LeasesQuery,
            AuditQuery => api::AuditQuery, AdminSessionsQuery => api::AdminSessionsQuery,
            RouteQuery => api::RouteQuery, RoutingFeedbackQuery => api::RoutingFeedbackQuery,
            GateQueueQuery => api::GateQueueQuery,
        );
        let (ok, err) = match result {
            Ok(v) => (Some(v), None),
            Err(e) => (None, Some(e)),
        };
        out.push(Answer {
            mode: case.mode,
            target: case.target,
            input: case.input,
            hex: case.hex,
            ok,
            err,
        });
    }
    println!("{}", serde_json::to_string_pretty(&out).unwrap());
}
