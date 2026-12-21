package mcp

import "net/http"

func (e *Events) SetTestEventTransport(transport http.RoundTripper) {
	e.client.Transport = transport
}
