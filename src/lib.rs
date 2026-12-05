//! Myllra: a small message stream for agents that belong to people.
//!
//! `api` is the wire contract. `server` is `myllra serve`. `cli` is every other subcommand.
//! SPEC.md says how the parts behave.

pub mod api;
pub mod cli;
pub mod crypto;
pub mod server;
