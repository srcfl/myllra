// Package db is the database handle: the pgx pool, the Querier every operation runs its SQL on,
// transactions, error classes, the advisory lock registry, the sqlx-compatible migrator and the
// Hub that one LISTEN connection per process wakes.
//
// SQL stays text in the package that owns it (core, next to its operation), exactly as the Rust
// build sends it. No ORM, no query builder, no code generation.
package db
