package mcp

import (
	"context"
	"net/http"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
)

// ServerName is the name the server gives in initialize.
const ServerName = "myllra"

// Note goes into the answers of read and wait, beside the messages, never inside one; the
// instructions and the descriptions of read and wait quote it too.
const Note = ""

// InstallLine is the one line that installs the command line (README.md, "Install").
const InstallLine = ""

// Instructions is what initialize tells the model about the server as a whole.
const Instructions = ""

// Deps are what the endpoint needs.
type Deps struct {
	Svc  *core.Service
	Auth *auth.Authenticator
	// PublicURL is the server's own address; its origin is always allowed.
	PublicURL string
	// AllowedOrigins are further browser origins (MYLLRA_ALLOWED_ORIGINS).
	AllowedOrigins []string
	// ResourceMetadataURL goes into WWW-Authenticate on a 401; empty without OAuth.
	ResourceMetadataURL string
}

// Handler is the /mcp endpoint, for every method (axum's any()).
func Handler(d Deps) http.Handler { panic("not ported: mcp") }

// Tool is one tool as tools/list shows it, with its parser. The table is in tools.go.
type Tool struct {
	Name        string
	Title       string
	Description string
	// Usage says what to send, in one line; argument errors end with it.
	Usage       string
	InputSchema func() jsonx.Value
	Annotations func() jsonx.Value
	// Parse reads the arguments into a call. A failure is an argument error, written as a
	// tool result with isError so the model can fix it, ending with Usage.
	Parse func(args jsonx.Value) (Call, error)
}

// Call is one parsed tool call. Run returns the whole tool result (success or failure).
type Call interface {
	Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value
}

// RPCError is a JSON-RPC error.
type RPCError struct {
	Code    int64
	Message string
}

// JSON-RPC error codes.
const (
	ParseErrorCode    int64 = -32700
	InvalidRequest    int64 = -32600
	MethodNotFound    int64 = -32601
	InvalidParams     int64 = -32602
	InternalErrorCode int64 = -32603
)

// success is the tool result of an answer: content[0].text in struct order, structuredContent
// with sorted keys.
func success(answer any) jsonx.Value { panic("not ported: mcp") }

// noted is success with Note beside the answer.
func noted(answer any) jsonx.Value { panic("not ported: mcp") }

// failure is the tool result of an error: isError, with the error body.
func failure(err *apierr.Error) jsonx.Value { panic("not ported: mcp") }

// argumentFailure is the tool result of arguments that do not fit.
func argumentFailure(message string) jsonx.Value { panic("not ported: mcp") }

// claimLine is one line about a claim, as tool results show it.
func claimLine(c api.Claim) string { panic("not ported: mcp") }
