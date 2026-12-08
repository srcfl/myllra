// Package keeper is myllra keeper (src/cli/keeper): the agent that looks after a Myllra. It
// watches CI, deploys, /healthz, open asks, routing and the partner gate, and hands what it finds
// to a worker (through the bridge's adapters) with a brief from docs/KEEPER.md.
//
// Two units write it: keeper (keeper.go, config.go, state.go, brief.go, gh.go, work.go,
// service.go) and keeper-watches (run.go: the watches and the loop).
package keeper
