// Package render is how the command line shows the server's answers as text
// (src/cli/render.rs): times, cleaned text, messages, asks and every list. Its own package so
// the commands, the wait and listen loops, the bridge and the keeper all use it without a cycle.
package render
