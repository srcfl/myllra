// Package bridge is myllra bridge (src/cli/bridge): it follows the stream of one or more agent
// sessions and hands each matching message to a local worker (exec, claude, herdr or
// antigravity), keeping threads, claims and state across restarts.
//
// Two units write it: bridge-worker (config.go, adapters.go: the TOML config and how a worker
// runs) and bridge (bridge.go, runner.go, state.go, service.go: the command, the loop, the state
// file, the service). The keeper uses the config, the adapters and the state helpers.
package bridge
