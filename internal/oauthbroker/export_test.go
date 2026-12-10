package oauthbroker

import (
	"context"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/tokens"
)

// What the tests of package oauthbroker_test (which can use the test database) reach inside for.

// NewAgentChoice is the value of the picker's radio for a new agent.
const NewAgentChoice = newAgentChoice

// NewTestBroker is a broker over svc, with no Google behind it.
func NewTestBroker(svc *core.Service) *Broker {
	return &Broker{cfg: Config{PublicURL: "https://myllra.example"}, svc: svc}
}

// StoreChoice keeps a choice for personID, as the page after Google does, under id and csrf.
func StoreChoice(ctx context.Context, d *db.DB, id, csrf, clientID, redirectURI string, personID int64, expires time.Time) error {
	g := &grant{clientID: clientID, redirectURI: redirectURI, codeChallenge: "challenge", scopes: []byte("[]")}
	return insertChoice(ctx, d.Pool, tokens.Hash(id), csrf, g, personID, expires)
}

// ShowPicker writes the picker for a person who has the agents with the given handles.
func (b *Broker) ShowPicker(ctx context.Context, w http.ResponseWriter, clientID, redirectURI string, personID int64, personHandle string, handles ...string) error {
	agents := make([]choiceAgent, len(handles))
	for i, h := range handles {
		agents[i] = choiceAgent{Handle: h, Name: h, IsMCP: h == personHandle+"-mcp"}
	}
	g := &grant{clientID: clientID, redirectURI: redirectURI, codeChallenge: "challenge", scopes: []byte("[]")}
	return b.showChoice(ctx, w, g, personID, personHandle, personHandle, agents, nil, b.now().Add(choiceTTL), nil)
}

// SuggestNewAgent is what the "new agent" fields start with.
func SuggestNewAgent(ctx context.Context, d *db.DB, personHandle, app string) (handle, name, kind string, err error) {
	f, err := suggestNewAgent(ctx, d.Pool, personHandle, app)
	return f.Handle, f.Name, f.Kind, err
}
