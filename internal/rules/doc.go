// Package rules holds the checks on names, sizes and labels that every operation shares
// (src/server/rules.rs). Each check returns an *apierr.Error with the Rust build's text; keep the
// order of checks in a caller as Rust has it, so the same error comes first. Plain logic, no
// database.
package rules
