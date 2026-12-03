//! The one binary: `myller serve` runs the server, every other subcommand is the command line.

use std::process::ExitCode;

#[tokio::main]
async fn main() -> ExitCode {
    myller::crypto::init_pqc_tls();
    myller::cli::run().await
}
