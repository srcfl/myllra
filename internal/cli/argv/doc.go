// Package argv parses a command line the way clap did for the Rust build, so every invocation
// that worked keeps working with the same help, version and error text: long flags with = or a
// separate value, short flags, global flags anywhere after the command, subcommand aliases,
// positional arguments, value parsers with ranges, conflicts and requirements, and the usage
// errors as one line. It knows nothing of Myllra: the command tree is data that package cli
// declares (unit argv).
package argv
