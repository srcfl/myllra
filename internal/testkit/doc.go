// Package testkit is the harness Go tests share, a port of tests/common/mod.rs: a fresh database
// named myllra_<random>_test made through TEST_DATABASE_URL (refused unless its name ends in
// _test), a real server on a free port against it, and an HTTP client bound to one key and one
// session. A test that needs the database is skipped when TEST_DATABASE_URL is unset. It drops
// only databases it made itself, also when the test fails.
package testkit
