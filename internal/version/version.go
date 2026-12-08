// Package version holds the version of this build. The file VERSION beside this one is the one
// place it is written. The compiler embeds it, so every build (go build, go install, go test, the
// image and a release) answers the same --version, Myllra-Version header, User-Agent, MCP
// serverInfo and latest_version, with no flag to remember. The release and deploy workflows read
// the same file. A release raises it there (README.md, "Make a release").
package version

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var file string

// Version is the semantic version, without a leading v, such as 0.11.1.
var Version = strings.TrimSpace(file)
