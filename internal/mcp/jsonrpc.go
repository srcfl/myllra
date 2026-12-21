package mcp

import (
	"fmt"

	"github.com/srcfl/myllra/internal/jsonx"
)

// JSON-RPC 2.0, as much of it as MCP over HTTP needs: read one message, write one answer
// (src/server/mcp/jsonrpc.rs). Batches are not supported; MCP dropped them in 2025-06-18. No
// MCP in here.

// RPCError is a JSON-RPC error: a code and one sentence.
type RPCError struct {
	Code    int64
	Message string
	Data    map[string]string
}

// JSON-RPC error codes.
const (
	// ParseErrorCode: the body is not JSON.
	ParseErrorCode int64 = -32700
	// InvalidRequest: the JSON is not a JSON-RPC message this server takes.
	InvalidRequest int64 = -32600
	// MethodNotFound: no such method.
	MethodNotFound int64 = -32601
	// InvalidParams: the method exists but its params do not fit.
	InvalidParams int64 = -32602
	// InternalErrorCode is JSON-RPC's code for a failure of the server itself. This server
	// answers such failures inside a tool result instead, so it never sends it.
	InternalErrorCode int64 = -32603
)

// invalidParams is -32602 with message.
func invalidParams(message string) *RPCError {
	return &RPCError{Code: InvalidParams, Message: message}
}

// messageKind tells the three kinds of JSON-RPC message apart.
type messageKind int

const (
	// request wants an answer.
	request messageKind = iota
	// notification wants none.
	notification
	// response is the client's answer to a request from the server. This server sends none, so
	// it only takes these in.
	response
)

// message is one JSON-RPC message from the client.
type message struct {
	kind messageKind
	// id, of a request: a string or an integer, echoed as it came.
	id jsonx.Value
	// method, of a request or a notification.
	method string
	// params, of a request: null when missing or null, otherwise an object or an array (an array
	// is kept for the method to refuse).
	params jsonx.Value
}

// envelopeError is a body that could not be read as a request; the answer goes out with HTTP 400.
type envelopeError struct {
	// id is the request's id when one could be read, else null.
	id  jsonx.Value
	err RPCError
}

// answer is the JSON-RPC answer to send.
func (e *envelopeError) answer() rpcFailure { return failureAnswer(e.id, &e.err) }

// parseMessage reads one JSON-RPC message from the body, by serde_json's reading of JSON, so a
// body that is no JSON is refused with serde_json's own words.
func parseMessage(body []byte) (message, *envelopeError) {
	var v jsonx.Value
	if err := jsonx.DecodeStrict(body, &v, jsonx.DecodeOptions{}); err != nil {
		return message{}, &envelopeError{err: RPCError{Code: ParseErrorCode, Message: fmt.Sprintf(
			"The body is not JSON (%s); send one JSON-RPC 2.0 message as JSON.", err.Error())}}
	}
	if _, isArray := v.AsArray(); isArray {
		return message{}, &envelopeError{err: RPCError{Code: InvalidRequest,
			Message: "Batches are not supported; send one JSON-RPC message per request."}}
	}
	object, isObject := v.AsObject()
	if !isObject {
		return message{}, &envelopeError{err: RPCError{Code: InvalidRequest,
			Message: "A JSON-RPC message is a JSON object."}}
	}
	return readObject(object)
}

func readObject(object map[string]jsonx.Value) (message, *envelopeError) {
	id, hasID := object["id"]
	idOK := hasID && isValidID(id)
	// Echo the id in an error only when it is one the client could match.
	var echo jsonx.Value
	if idOK {
		echo = id
	}
	invalid := func(text string) (message, *envelopeError) {
		return message{}, &envelopeError{id: echo, err: RPCError{Code: InvalidRequest, Message: text}}
	}

	if version, _ := object["jsonrpc"].AsString(); version != "2.0" {
		return invalid(`Set "jsonrpc" to "2.0".`)
	}
	rawMethod, hasMethod := object["method"]
	if !hasMethod {
		_, hasResult := object["result"]
		_, hasError := object["error"]
		if hasResult || hasError {
			return message{kind: response}, nil
		}
		return invalid(`A request needs a "method".`)
	}
	method, isString := rawMethod.AsString()
	if !isString {
		return invalid(`"method" must be a string.`)
	}
	params := object["params"]
	_, isObject := params.AsObject()
	_, isArray := params.AsArray()
	if !params.IsNull() && !isObject && !isArray {
		return invalid(`"params" must be an object.`)
	}
	switch {
	case !hasID:
		return message{kind: notification, method: method}, nil
	case idOK:
		return message{kind: request, id: id, method: method, params: params}, nil
	}
	return invalid(`"id" must be a string or an integer.`)
}

// isValidID: MCP allows a string or an integer, and never null.
func isValidID(id jsonx.Value) bool {
	if _, isString := id.AsString(); isString {
		return true
	}
	n, isNumber := id.AsNumber()
	return isNumber && !n.IsFloat()
}

// rpcResult is a success answer. Every answer is written with its keys sorted (jsonx.MarshalSorted),
// as serde_json wrote the json! value it was.
type rpcResult struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      jsonx.Value `json:"id"`
	Result  any         `json:"result"`
}

// rpcFailure is an error answer.
type rpcFailure struct {
	JSONRPC string       `json:"jsonrpc"`
	ID      jsonx.Value  `json:"id"`
	Error   rpcErrorBody `json:"error"`
}

type rpcErrorBody struct {
	Code    int64             `json:"code"`
	Message string            `json:"message"`
	Data    map[string]string `json:"data,omitempty"`
}

func resultAnswer(id jsonx.Value, result any) rpcResult {
	return rpcResult{JSONRPC: "2.0", ID: id, Result: result}
}

func failureAnswer(id jsonx.Value, err *RPCError) rpcFailure {
	return rpcFailure{JSONRPC: "2.0", ID: id, Error: rpcErrorBody{Code: err.Code, Message: err.Message, Data: err.Data}}
}
