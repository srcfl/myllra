package mcp

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/srcfl/myllra/internal/apierr"
)

// The MCP protocol versions this server speaks, and the MCP-Protocol-Version header
// (src/server/mcp/version.rs).

// supportedVersions are newest first. The tools, the instructions and plain JSON answers mean
// the same in each.
var supportedVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// versionHeader is the header a client sends on each request after initialize.
const versionHeader = "Mcp-Protocol-Version"

// negotiate is the version to answer initialize with: the client's when this server speaks it,
// else the newest, and the client decides whether it can go on.
func negotiate(client string) string {
	if slices.Contains(supportedVersions, client) {
		return client
	}
	return supportedVersions[0]
}

// checkVersionHeader lets a request without the header through: clients older than 2025-06-18
// send none. A version this server does not speak is 400 invalid. Only the first value counts.
func checkVersionHeader(h http.Header) *apierr.Error {
	values := h.Values(versionHeader)
	if len(values) == 0 || slices.Contains(supportedVersions, values[0]) {
		return nil
	}
	return apierr.Invalid(fmt.Sprintf(
		"This server does not speak the MCP-Protocol-Version you sent; it speaks %s. Initialize again.",
		strings.Join(supportedVersions, ", ")))
}
