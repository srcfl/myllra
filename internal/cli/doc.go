// Package cli is the myllra command line (src/cli/mod.rs and the commands): the command tree as
// data for package argv, Main, and one function per command. Every command runs with a
// *cmdenv.Run, talks to the server through package client, and shows answers with package render.
// myllra serve and myllra migrate hand over to package server.
//
// Exit codes: 0 done, 1 a failure (one line, `myllra: <message>`), 2 a wait that timed out.
package cli
