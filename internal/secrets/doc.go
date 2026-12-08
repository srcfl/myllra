// Package secrets finds what looks like a key or a password in a text (src/server/secrets.rs),
// so a post that holds one is refused and an incoming hook's text is masked. Plain logic.
// Neither a Found nor a log line may point at the secret itself.
package secrets
