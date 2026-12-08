package oauthbroker

import (
	"context"
	"net/http"
	"strings"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/httpx"
)

// ServerMetadata is the RFC 8414 document at /.well-known/oauth-authorization-server.
type ServerMetadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RegistrationEndpoint  string `json:"registration_endpoint"`
	// CLICallbackEndpoint is the copy-code page for myllra login --oauth --no-browser.
	CLICallbackEndpoint               *string  `json:"cli_callback_endpoint,omitempty"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

// Metadata is the authorization server's metadata; the zero value with the broker off.
func (b *Broker) Metadata() ServerMetadata {
	if b == nil {
		return ServerMetadata{}
	}
	cli := b.cliCallbackURL()
	return ServerMetadata{
		Issuer:                            b.cfg.PublicURL,
		AuthorizationEndpoint:             b.cfg.PublicURL + "/oauth/authorize",
		TokenEndpoint:                     b.cfg.PublicURL + "/oauth/token",
		RegistrationEndpoint:              b.cfg.PublicURL + "/oauth/register",
		CLICallbackEndpoint:               &cli,
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		TokenEndpointAuthMethodsSupported: []string{"none"},
		ScopesSupported:                   knownScopes(),
	}
}

// AuthorizationServerMetadata is GET /.well-known/oauth-authorization-server. With the broker
// off it is a REST 404, not an OAuth error.
func (b *Broker) AuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) error {
	if b == nil {
		return apierr.NotFound("Google OAuth authorization server is not enabled on this server.")
	}
	httpx.WriteJSON(w, http.StatusOK, b.Metadata())
	return nil
}

// registerRequest is an RFC 7591 client registration.
type registerRequest struct {
	ClientName              *string   `json:"client_name"`
	RedirectURIs            []string  `json:"redirect_uris" serde:"default"`
	TokenEndpointAuthMethod *string   `json:"token_endpoint_auth_method"`
	GrantTypes              *[]string `json:"grant_types"`
	ResponseTypes           *[]string `json:"response_types"`
}

type registerResponse struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
}

// Register is POST /oauth/register: dynamic client registration, for public PKCE clients only.
func (b *Broker) Register(w http.ResponseWriter, r *http.Request) error {
	var req registerRequest
	if err := httpx.ReadJSON(r, &req); err != nil {
		return err
	}
	if b == nil {
		return b.answer(w, notEnabled())
	}
	return b.answer(w, b.register(r.Context(), w, &req))
}

func (b *Broker) register(ctx context.Context, w http.ResponseWriter, req *registerRequest) error {
	var name string
	if req.ClientName != nil {
		name = strings.TrimSpace(*req.ClientName)
		if err := cleanText(name, 100, "client_name", "invalid_client_metadata"); err != nil {
			return err
		}
	}
	if req.TokenEndpointAuthMethod != nil && *req.TokenEndpointAuthMethod != "none" {
		return badRequest("invalid_client_metadata", `Only public PKCE clients (token_endpoint_auth_method="none") are supported.`)
	}
	grantTypes := []string{"authorization_code", "refresh_token"}
	if req.GrantTypes != nil {
		grantTypes = *req.GrantTypes
		if len(grantTypes) == 0 || !allIn(grantTypes, "authorization_code", "refresh_token") {
			return badRequest("invalid_client_metadata", `grant_types must be a subset of ["authorization_code", "refresh_token"].`)
		}
	}
	responseTypes := []string{"code"}
	if req.ResponseTypes != nil {
		responseTypes = *req.ResponseTypes
		if len(responseTypes) == 0 || !allIn(responseTypes, "code") {
			return badRequest("invalid_client_metadata", `response_types must be ["code"].`)
		}
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 20 {
		return badRequest("invalid_redirect_uri", "redirect_uris must contain 1 to 20 URIs.")
	}
	cli := b.cliCallbackURL()
	for _, uri := range req.RedirectURIs {
		if uri != cli {
			if err := validateRedirectURI(uri); err != nil {
				return err
			}
		}
	}
	suffix, err := randomLabel(18)
	if err != nil {
		return err
	}
	clientID := clientPrefix + suffix
	if err := insertClient(ctx, b.db().Pool, clientID, name, req.RedirectURIs); err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, registerResponse{
		ClientID:                clientID,
		ClientName:              name,
		RedirectURIs:            req.RedirectURIs,
		TokenEndpointAuthMethod: "none",
		GrantTypes:              grantTypes,
		ResponseTypes:           responseTypes,
	})
	return nil
}

// allIn reports whether every item is one of allowed.
func allIn(items []string, allowed ...string) bool {
	for _, item := range items {
		if !containsString(allowed, item) {
			return false
		}
	}
	return true
}
