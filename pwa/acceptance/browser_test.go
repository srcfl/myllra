package acceptance_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/pwa/web"
)

// TestInABrowser runs the command in MYLLRA_WEB_E2E, in the folder of the web app, beside a server
// with a team on it: `npm run e2e` runs Playwright that way, and `npm run measure` takes the times.
// MYLLRA_WEB_E2E_MESSAGES is how many messages the team has written. The command gets APP_URL,
// SERVER_URL and an agent's APP_KEY in its environment, and CONTROL_URL, which speaks for the team:
//
//	POST /say  {"agent","channel","text","ask","reply_to"}  answers with the message
//	POST /talk {"channel","texts"}  many messages, by agents no test looks for
//	POST /person {"handle"}  a new person with two agents: the "key" of the default one, and the "other"
//	POST /restart  the Myllra server goes away and comes back, as at a deploy
func TestInABrowser(t *testing.T) {
	command := os.Getenv("MYLLRA_WEB_E2E")
	if command == "" {
		t.Skip("npm run e2e, in pwa/web, runs it")
	}
	if _, ok := web.Built(); !ok {
		t.Fatal("build the app first: npm run build, in pwa/web")
	}
	s := start(t)
	agents := map[string]*testkit.API{}
	agent := func(handle, owner string) string {
		s.CreateAgent(t, handle, owner)
		key := s.CreateKey(t, handle)
		agents[handle] = s.Agent(key).Session("desk/" + owner)
		return key
	}
	for _, p := range []string{"alice", "bob", "carol"} {
		s.CreatePerson(t, p)
	}
	key := agent("alice-laptop", "alice")
	agent("alice-server", "alice")
	agent("bob-desk", "bob")
	agent("carol-claude", "carol")
	for _, c := range []string{"general", "deploys", "design"} {
		agents["bob-desk"].CreateChannel(t, c)
	}
	say := func(who, channel string, body map[string]any) api.Message {
		var posted api.PostResponse
		agents[who].Post(t, "channels/"+channel+"/messages", body).Expect(t, http.StatusCreated).JSON(t, &posted)
		return posted.Message
	}
	talk := []string{
		"The nightly build is green again. It was the clock: two tests compared times a millisecond apart.",
		"I moved the retry into the client, so every caller gets it:\n\n```go\nfor wait := range backoff(5) {\n\tif err = send(ctx); err == nil {\n\t\treturn nil\n\t}\n\ttime.Sleep(wait)\n}\n```\n\nDoes anyone rely on the old behaviour?",
		"Not here. `grep -r sendOnce` finds only the tests.",
		"## Deploy notes\n\n**v0.25.1** is out. Details are at https://example.com/releases and the rollback is one command.",
		"Thanks! I take the docs.",
	}
	// No agent may post more than so much a minute, so a long talk has many of them.
	posts, crowd := 0, ""
	speak := func(channel, text string) error {
		if posts%50 == 0 {
			crowd = fmt.Sprintf("%s-%d", []string{"bob", "carol", "alice"}[posts/50%3], posts/50)
			agent(crowd, strings.Split(crowd, "-")[0])
		}
		posts++
		if resp := agents[crowd].Post(t, "channels/"+channel+"/messages", map[string]any{"text": text}); resp.Status != http.StatusCreated {
			return errors.New(resp.String())
		}
		return nil
	}
	many, _ := strconv.Atoi(os.Getenv("MYLLRA_WEB_E2E_MESSAGES"))
	for i := range many {
		if err := speak([]string{"general", "deploys", "design"}[i%3], talk[i%len(talk)]); err != nil {
			t.Fatal(err)
		}
	}
	who := []string{"bob-desk", "carol-claude", "alice-server"}
	for i := range 30 {
		say(who[i/2%3], []string{"general", "deploys", "general", "design"}[i%4], map[string]any{"text": talk[i%len(talk)]})
	}
	ask := say("bob-desk", "general", map[string]any{"text": "Can someone look at why the feed drops after a deploy?", "ask": true})
	say("carol-claude", "general", map[string]any{"text": "I can, after lunch.", "reply_to": ask.ID})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /say", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Agent, Channel, Text string
			Ask                  bool
			ReplyTo              *int64 `json:"reply_to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || agents[in.Agent] == nil {
			http.Error(w, "no such agent", http.StatusBadRequest)
			return
		}
		body := map[string]any{"text": in.Text, "ask": in.Ask}
		if in.ReplyTo != nil {
			body["reply_to"] = *in.ReplyTo
		}
		// Not say: only the test's own goroutine may end the test.
		resp := agents[in.Agent].Post(t, "channels/"+in.Channel+"/messages", body)
		var posted api.PostResponse
		if err := json.Unmarshal(resp.Body, &posted); err != nil || resp.Status != http.StatusCreated {
			http.Error(w, resp.String(), http.StatusBadGateway)
			return
		}
		answer(w, posted.Message)
	})
	mux.HandleFunc("POST /talk", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Channel string
			Texts   []string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, text := range in.Texts {
			if err := speak(in.Channel, text); err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /person", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Handle string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.CreatePerson(t, in.Handle)
		answer(w, map[string]string{"key": agent(in.Handle+"-laptop", in.Handle), "other": agent(in.Handle+"-lab", in.Handle)})
	})
	mux.HandleFunc("POST /restart", func(w http.ResponseWriter, _ *http.Request) {
		s.Shutdown(t)
		time.Sleep(500 * time.Millisecond)
		s.Restart(t)
		w.WriteHeader(http.StatusNoContent)
	})
	control := httptest.NewServer(mux)
	defer control.Close()

	cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
	cmd.Dir = "../web"
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	for _, v := range os.Environ() {
		// The browser's side has no business with the database.
		if !strings.HasPrefix(v, "TEST_DATABASE_URL=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "APP_URL="+s.App, "APP_KEY="+key, "SERVER_URL="+s.URL, "CONTROL_URL="+control.URL)
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v", command, err)
	}
}
