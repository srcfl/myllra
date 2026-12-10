package mcp

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
)

// What a tool got, as an MCP tool result (src/server/mcp/results.rs). A success carries the JSON
// of the REST answer twice: as compact text in the answer's own field order, for a model to
// read, and as structuredContent with sorted keys, for a program. A failure is a result with
// isError: true, not a JSON-RPC error, so the model sees it and can try again; its
// structuredContent is the body REST would send, {"error": {...}}.

// success is the tool result of an answer.
func success(answer any) jsonx.Value {
	text, err := jsonx.Marshal(answer)
	var structured jsonx.Value
	if err == nil {
		structured, err = jsonx.Parse(text)
	}
	if err != nil {
		slog.Error("could not turn a tool answer into JSON", "error", err.Error())
		return failure(apierr.Internal())
	}
	return resultValue(string(text), structured, false)
}

// noted is success with Note beside the answer, for answers that carry what others wrote.
func noted(answer any) jsonx.Value { return success(withNote(answer)) }

// failure is the tool result of an error from an operation: its code and message, and the claim
// that stands in the way when there is one.
func failure(err *apierr.Error) jsonx.Value {
	text := err.Code + ": " + err.Message
	if err.Claim != nil {
		text += " " + claimLine(*err.Claim)
	}
	structured, jerr := jsonx.ValueOf(err.Body())
	if jerr != nil {
		// An error body is plain strings and a claim; it always turns into JSON.
		panic(jerr)
	}
	return resultValue(text, structured, true)
}

// argumentFailure is the tool result of arguments the tool cannot use: the same shape as an
// invalid error from an operation.
func argumentFailure(message string) jsonx.Value { return failure(apierr.Invalid(message)) }

func resultValue(text string, structured jsonx.Value, isError bool) jsonx.Value {
	return jsonx.Object(map[string]jsonx.Value{
		"content": jsonx.Array(jsonx.Object(map[string]jsonx.Value{
			"type": jsonx.Str("text"),
			"text": jsonx.Str(text),
		})),
		"structuredContent": structured,
		"isError":           jsonx.Bool(isError),
	})
}

// withNotice is result with notice after its text, as a second text item of its content, so
// that a model reads it with the answer. The structured answer stays as it was.
func withNotice(result jsonx.Value, notice string) jsonx.Value {
	fields, ok := result.AsObject()
	if !ok {
		return result
	}
	content, _ := fields["content"].AsArray()
	fields["content"] = jsonx.Array(append(content, jsonx.Object(map[string]jsonx.Value{
		"type": jsonx.Str("text"),
		"text": jsonx.Str(notice),
	}))...)
	return jsonx.Object(fields)
}

// claimTime is how a claim line writes a time: chrono's "%Y-%m-%d %H:%M:%SZ" in UTC.
const claimTime = "2006-01-02 15:04:05Z"

// claimLine says who has the claim, and until when, in one sentence.
func claimLine(c api.Claim) string {
	who := fmt.Sprintf("agent %s (of %s, session %s)", c.Agent, c.Owner, c.Session)
	if c.Hook != nil && *c.Hook != "" {
		who = fmt.Sprintf("hook %s (of %s)", *c.Hook, c.Owner)
	}
	until := c.ExpiresAt.UTC().Format(claimTime)
	switch c.State {
	case api.ClaimHeld:
		return fmt.Sprintf("The claim: %s holds it until %s.", who, until)
	case api.ClaimExpired:
		return fmt.Sprintf("The claim: %s held it until %s; it has run out.", who, until)
	case api.ClaimDone:
		when, outcome := "", ""
		if c.DoneAt != nil {
			when = " at " + c.DoneAt.UTC().Format(claimTime)
		}
		if c.OutcomeID != nil {
			outcome = fmt.Sprintf("; the outcome is message %d", *c.OutcomeID)
		}
		return fmt.Sprintf("The claim: %s closed it%s%s.", who, when, outcome)
	case api.ClaimAwaitingPerson:
		answer := ""
		if c.AnswerID != nil {
			answer = fmt.Sprintf(" in message %d", *c.AnswerID)
		}
		return fmt.Sprintf("The claim: %s answered it%s; it waits for the person it names to ack it in /portal.", who, answer)
	}
	return fmt.Sprintf("The claim: %s, until %s.", who, until)
}

// withNote puts Note first, beside the answer's own fields, as Rust's Noted<T> with
// #[serde(flatten)] did. The answer must write as a JSON object.
func withNote(answer any) notedAnswer { return notedAnswer{answer: answer} }

type notedAnswer struct{ answer any }

// MarshalJSON writes {"note": Note, then the answer's fields in their own order}.
func (n notedAnswer) MarshalJSON() ([]byte, error) {
	body, err := jsonx.Marshal(n.answer)
	if err != nil {
		return nil, err
	}
	if len(body) < 2 || body[0] != '{' {
		return nil, errors.New("mcp: can only put the note beside the fields of an object")
	}
	var out bytes.Buffer
	out.WriteString(`{"note":`)
	out.WriteString(jsonx.String(Note))
	if len(body) > 2 {
		out.WriteByte(',')
	}
	out.Write(body[1:])
	return out.Bytes(), nil
}
