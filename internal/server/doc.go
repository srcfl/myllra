// Package server is the composition root (src/server/mod.rs, state.rs, notify.rs, error.rs,
// ops/mod.rs, lib.rs, main.rs): the configuration from the environment, and Start, which
// runs the migrations, opens the pool, makes the Service and the transports, starts the LISTEN
// task and the webhook worker, and listens (plain or TLS). Nothing else imports it but the
// command line and the tests.
package server
