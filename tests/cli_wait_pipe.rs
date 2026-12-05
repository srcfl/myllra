//! `myllra wait` whose standard output is closed: it must not ack what nobody read.
//!
//! This sits in its own file, so its test binary runs no other test: no other process is being
//! started at the moment the pipe closes, and none can hold a copy of the pipe's read end.

mod cli_support;

use cli_support::*;
use myllra::api::*;

#[test]
fn closed_standard_output_means_no_ack() {
    let home = TempDir::new();
    let fake = Fake::start();
    let gate = fake.reply_gated(
        "GET",
        "/api/v1/wait",
        200,
        &WaitResponse {
            messages: vec![message(6, "nobody reads this")],
            cursor: 6,
            more: false,
        },
    );
    fake.reply("POST", "/api/v1/ack", 200, &AckResponse { cursor: 6 });
    let mut child = Myllra::new(&fake, &home).args(&["wait"]).spawn();
    // Close the read end, and only then let the messages go out.
    drop(child.stdout.take());
    gate.open();
    let output = child.wait_with_output().unwrap();
    assert_eq!(output.status.code(), Some(1), "{output:#?}");
    let stderr = String::from_utf8(output.stderr).unwrap();
    assert!(
        stderr.starts_with("myllra: could not write to standard output"),
        "{stderr}"
    );
    assert!(stderr.contains("nothing was acked"), "{stderr}");
    let seen = fake.seen();
    assert_eq!(seen.len(), 1, "{seen:#?}");
    assert!(seen[0].is("GET", "/api/v1/wait"));
    assert!(!seen[0].gate_timed_out);
}
