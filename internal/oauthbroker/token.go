package oauthbroker

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/tokens"
)

// tokenRequest is a request to POST /oauth/token, form-encoded or JSON.
type tokenRequest struct {
	GrantType    string  `json:"grant_type" serde:"default"`
	Code         *string `json:"code"`
	RedirectURI  *string `json:"redirect_uri"`
	ClientID     *string `json:"client_id"`
	CodeVerifier *string `json:"code_verifier"`
	RefreshToken *string `json:"refresh_token"`
	Resource     *string `json:"resource"`
	Scope        *string `json:"scope"`
}

// tokenResponse is the RFC 6749 §5.1 answer.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// Token is POST /oauth/token: an authorization code or a refresh token for a new token pair.
func (b *Broker) Token(w http.ResponseWriter, r *http.Request) error {
	body, err := httpx.ReadBody(r)
	if err != nil {
		return err
	}
	if b == nil {
		return b.answer(w, notEnabled())
	}
	return b.answer(w, b.token(r.Context(), w, r.Header, body))
}

func (b *Broker) token(ctx context.Context, w http.ResponseWriter, h http.Header, body []byte) error {
	req, err := parseTokenRequest(h, body)
	if err != nil {
		return err
	}
	var answer *tokenResponse
	switch req.GrantType {
	case "authorization_code":
		answer, err = b.redeemCode(ctx, req)
	case "refresh_token":
		answer, err = b.refresh(ctx, req)
	default:
		return badRequest("unsupported_grant_type", `grant_type must be "authorization_code" or "refresh_token".`)
	}
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, answer)
	return nil
}

// parseTokenRequest reads JSON when the content type says so, or when there is none and the
// body starts with '{'; a form otherwise.
func parseTokenRequest(h http.Header, body []byte) (*tokenRequest, error) {
	contentType := ""
	if values := h.Values("Content-Type"); len(values) > 0 && isVisibleASCII(values[0]) {
		contentType = asciiLower(values[0])
	}
	first := -1
	for _, c := range body {
		if c != ' ' && c != '\t' && c != '\n' && c != '\x0c' && c != '\r' {
			first = int(c)
			break
		}
	}
	var req tokenRequest
	if strings.HasPrefix(contentType, "application/json") || (contentType == "" && first == '{') {
		if err := jsonx.DecodeStrict(body, &req, jsonx.DecodeOptions{}); err != nil {
			return nil, badRequest("invalid_request", "Malformed JSON token request body.")
		}
		return &req, nil
	}
	if !utf8.Valid(body) {
		return nil, badRequest("invalid_request", "Token request body must be UTF-8.")
	}
	for _, f := range parseFormString(string(body)) {
		value := f.Value
		switch f.Name {
		case "grant_type":
			req.GrantType = value
		case "code":
			req.Code = &value
		case "redirect_uri":
			req.RedirectURI = &value
		case "client_id":
			req.ClientID = &value
		case "code_verifier":
			req.CodeVerifier = &value
		case "refresh_token":
			req.RefreshToken = &value
		case "resource":
			req.Resource = &value
		case "scope":
			req.Scope = &value
		}
	}
	return &req, nil
}

// redeemCode is the authorization_code grant: a code, once, for the client and redirect_uri it
// was issued to, with the PKCE verifier of its challenge.
func (b *Broker) redeemCode(ctx context.Context, req *tokenRequest) (*tokenResponse, error) {
	code, clientID, redirectURI, verifier := deref(req.Code), deref(req.ClientID), deref(req.RedirectURI), deref(req.CodeVerifier)
	switch {
	case code == "":
		return nil, badRequest("invalid_request", "Missing code.")
	case clientID == "":
		return nil, badRequest("invalid_request", "Missing client_id.")
	case redirectURI == "":
		return nil, badRequest("invalid_request", "Missing redirect_uri.")
	case verifier == "":
		return nil, badRequest("invalid_request", "Missing code_verifier.")
	}
	if err := cleanText(code, 512, "code", "invalid_request"); err != nil {
		return nil, err
	}
	if err := cleanText(clientID, 128, "client_id", "invalid_request"); err != nil {
		return nil, err
	}
	if err := cleanText(redirectURI, 2048, "redirect_uri", "invalid_request"); err != nil {
		return nil, err
	}
	if !isValidPKCE(verifier) {
		return nil, badRequest("invalid_grant", "Malformed code_verifier.")
	}

	var answer *tokenResponse
	// An expired code stays spent: that refusal commits.
	var refusal error
	err := b.db().InTx(ctx, func(tx pgx.Tx) error {
		g, err := spendCode(ctx, tx, tokens.Hash(code))
		if err != nil {
			return err
		}
		if g == nil {
			return badRequest("invalid_grant", "Authorization code is unknown or has already been used.")
		}
		if !g.expiresAt.After(b.now()) {
			refusal = badRequest("invalid_grant", "Authorization code has expired.")
			return nil
		}
		if g.clientID != clientID || g.redirectURI != redirectURI {
			return badRequest("invalid_grant", "client_id or redirect_uri does not match the authorization code.")
		}
		if err := b.ensureClientEnabled(ctx, tx, clientID, redirectURI); err != nil {
			return err
		}
		if res := strings.TrimSpace(deref(req.Resource)); res != "" && g.resource != nil &&
			strings.TrimRight(res, "/") != strings.TrimRight(*g.resource, "/") {
			return badRequest("invalid_grant", "resource does not match the authorization code.")
		}
		if !equalSecret(s256(verifier), g.codeChallenge) {
			return badRequest("invalid_grant", "PKCE code_verifier does not match code_challenge.")
		}
		if err := ensureLiveGrant(ctx, tx, g.personID, g.agentID); err != nil {
			return err
		}
		family, err := randomLabel(16)
		if err != nil {
			return err
		}
		answer, err = b.issueTokenPair(ctx, tx, family, g.clientID, g.personID, g.agentID, stringsOf(g.scopes))
		return err
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, refusal
	}
	return answer, nil
}

// refresh is the refresh_token grant: each refresh token works once. One used again revokes its
// whole family, since either the client or a thief holds a copy.
func (b *Broker) refresh(ctx context.Context, req *tokenRequest) (*tokenResponse, error) {
	token := deref(req.RefreshToken)
	if token == "" {
		return nil, badRequest("invalid_request", "Missing refresh_token.")
	}
	if err := cleanText(token, 512, "refresh_token", "invalid_request"); err != nil {
		return nil, err
	}

	var answer *tokenResponse
	// A reused refresh token revokes its family, and that refusal commits.
	var refusal error
	err := b.db().InTx(ctx, func(tx pgx.Tx) error {
		g, err := lockRefresh(ctx, tx, tokens.Hash(token))
		if err != nil {
			return err
		}
		if g == nil {
			return badRequest("invalid_grant", "Unknown refresh token.")
		}
		if cid := deref(req.ClientID); cid != "" && cid != g.clientID {
			return badRequest("invalid_grant", "client_id does not match the refresh token.")
		}
		if err := b.ensureClientEnabled(ctx, tx, g.clientID, ""); err != nil {
			return err
		}
		if g.revokedAt != nil {
			if err := revokeFamily(ctx, tx, g.familyID); err != nil {
				return err
			}
			refusal = badRequest("invalid_grant", "Refresh token has already been used or revoked; token family revoked.")
			return nil
		}
		if !g.refreshExpiresAt.After(b.now()) {
			return badRequest("invalid_grant", "Refresh token has expired.")
		}
		if err := ensureLiveGrant(ctx, tx, g.personID, g.agentID); err != nil {
			return err
		}
		scopes := stringsOf(g.scopes)
		if raw := strings.TrimSpace(deref(req.Scope)); raw != "" {
			requested, err := parseRequestedScopes(&raw)
			if err != nil {
				return err
			}
			for _, s := range requested {
				if !slices.Contains(scopes, s) {
					return badRequest("invalid_scope", "Requested scopes exceed the grant's scopes.")
				}
			}
			scopes = requested
		}
		if err := revokeToken(ctx, tx, g.id); err != nil {
			return err
		}
		answer, err = b.issueTokenPair(ctx, tx, g.familyID, g.clientID, g.personID, g.agentID, scopes)
		return err
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, refusal
	}
	return answer, nil
}

// ensureLiveGrant refuses a grant whose person or agent was removed, or whose agent has run out.
func ensureLiveGrant(ctx context.Context, tx pgx.Tx, personID, agentID int64) error {
	live, err := isLiveGrant(ctx, tx, personID, agentID)
	if err != nil {
		return err
	}
	if !live {
		return forbidden("access_denied", "The person or agent for this grant has been removed or has run out.")
	}
	return nil
}

// issueTokenPair writes a new access and refresh token of family.
func (b *Broker) issueTokenPair(ctx context.Context, tx pgx.Tx, family, clientID string, personID, agentID int64, scopes []string) (*tokenResponse, error) {
	access, err := randomLabel(32)
	if err != nil {
		return nil, err
	}
	refresh, err := randomLabel(32)
	if err != nil {
		return nil, err
	}
	access, refresh = accessPrefix+access, refreshPrefix+refresh
	now := b.now()
	err = insertTokenPair(ctx, tx, tokenPair{
		familyID:         family,
		accessHash:       tokens.Hash(access),
		refreshHash:      tokens.Hash(refresh),
		clientID:         clientID,
		personID:         personID,
		agentID:          agentID,
		scopes:           scopes,
		accessExpiresAt:  now.Add(accessTTL),
		refreshExpiresAt: now.Add(refreshTTL),
	})
	if err != nil {
		return nil, err
	}
	return &tokenResponse{
		AccessToken:  access,
		TokenType:    "Bearer",
		ExpiresIn:    accessTTLSeconds,
		RefreshToken: refresh,
		Scope:        strings.Join(scopes, " "),
	}, nil
}
