//! Which `myllra` binary the tests run.
//!
//! By default that is the one Cargo built beside the tests. When `MYLLRA_TEST_BIN` names another
//! build, such as the Go port, the tests run that one instead: the command line tests start it,
//! and `TestServer` starts it as `myllra serve` rather than running the server in this process.
//! The tests then check that build from the outside, through the same contract.
//!
//! Both `common` and `cli_support` include this file, so the name of the variable lives in one
//! place.

#![allow(dead_code)] // Each test file uses a different part of it.

use std::path::PathBuf;

/// The variable that names another `myllra` binary to test.
pub const TEST_BIN: &str = "MYLLRA_TEST_BIN";

/// The binary `MYLLRA_TEST_BIN` names, made absolute, or `None` when it is not set.
pub fn external() -> Option<PathBuf> {
    let raw = std::env::var_os(TEST_BIN).filter(|v| !v.is_empty())?;
    // The tests start the binary from folders of their own, so a relative path would not hold.
    let path = std::path::absolute(&raw).unwrap_or_else(|err| {
        panic!("{TEST_BIN} is {raw:?}, which cannot be made absolute: {err}")
    });
    assert!(
        path.is_file(),
        "{TEST_BIN} is {}, which is not a file",
        path.display()
    );
    Some(path)
}

/// The `myllra` binary to run: the one `MYLLRA_TEST_BIN` names, else Cargo's own build.
pub fn myllra() -> PathBuf {
    external().unwrap_or_else(|| PathBuf::from(env!("CARGO_BIN_EXE_myllra")))
}
