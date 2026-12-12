package client

import (
	"fmt"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
)

func TestAuditDetailKeepsFieldsNamedWhy(t *testing.T) {
	const detail = `{"event":9007199254740993,"why":["manual",{"source":"test"}]}`
	var audit api.AuditResponse
	if problem, _ := parse(`{"entries":[{"id":1,"detail":`+detail+`}]}`, &audit); problem != "" {
		t.Fatal(problem)
	}
	if got := audit.Entries[0].Detail.String(); got != detail {
		t.Fatalf("audit detail changed: %s", got)
	}
}

func TestWaitReasonsStayWithTheirMessage(t *testing.T) {
	var wait api.WaitResponse
	body := `{"messages":[{"id":1,"why":["future","own","reply"]},{"id":2,"why":["future"]},{"id":3}]}`
	if problem, _ := parse(body, &wait); problem != "" {
		t.Fatal(problem)
	}
	if got := fmt.Sprint(wait.Messages[0].Why, wait.Messages[1].Why, wait.Messages[2].Why); got != "[own reply] [] []" {
		t.Errorf("reasons: %s", got)
	}
}

func BenchmarkParseWait(b *testing.B) {
	var messages []string
	for i := 1; i <= 20; i++ {
		messages = append(messages, fmt.Sprintf(`{"id":%d,"channel":"test","author":{"kind":"hook","name":"h","owner":"o"},
			"text":"check the latest run","reply_to":null,"ask":false,"mentions":[],"created_at":"2026-12-03T10:00:00Z",
			"redacted":false,"claim":null,"why":["follow","thread"]}`, i))
	}
	body := `{"messages":[` + strings.Join(messages, ",") + `],"cursor":20,"more":false}`
	b.ReportAllocs()
	for b.Loop() {
		var wait api.WaitResponse
		if problem, _ := parse(body, &wait); problem != "" {
			b.Fatal(problem)
		}
	}
}

func BenchmarkParseMe(b *testing.B) {
	const body = `{"agent":{"handle":"a","name":"A","owner":"o"},"owner":{"handle":"o","name":"O"},
		"session":"test","own_channel":"own-o","follows":["test"],"skills":[]}`
	b.ReportAllocs()
	for b.Loop() {
		var me api.Me
		if problem, _ := parse(body, &me); problem != "" {
			b.Fatal(problem)
		}
	}
}
