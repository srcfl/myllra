//! The one binary: `myllra serve` runs the server, every other subcommand is the command line.

use std::process::ExitCode;

#[tokio::main]
async fn main() -> ExitCode {
    myllra::crypto::init_pqc_tls();
    myllra::cli::run().await
}
