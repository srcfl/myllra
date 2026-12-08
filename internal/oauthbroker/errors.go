package oauthbroker

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/httpx"
)

// oauthError is a failure of the broker's own endpoints, in the RFC 6749 shape
// {"error", "error_description"} rather than apierr's.
type oauthError struct {
	status      int
	code        string
	description string
	// toClient sends it back to the client's redirect_uri (RFC 6749 §4.1.2.1) rather than
	// showing it as JSON in the browser, so the client hears of it at once. Only the callback
	// looks at it.
	toClient bool
}

func (e *oauthError) Error() string { return e.code + ": " + e.description }

func badRequest(code, description string) *oauthError {
	return &oauthError{status: http.StatusBadRequest, code: code, description: description}
}

func forbidden(code, description string) *oauthError {
	return &oauthError{status: http.StatusForbidden, code: code, description: description}
}

func serverError(description string) *oauthError {
	return &oauthError{status: http.StatusInternalServerError, code: "server_error", description: description}
}

// unavailable is 502: Google could not be reached or answered nonsense.
func unavailable(description string) *oauthError {
	return &oauthError{status: http.StatusBadGateway, code: "temporarily_unavailable", description: description}
}

func (e *oauthError) forClient() *oauthError {
	e.toClient = true
	return e
}

// notEnabled is what every broker endpoint answers when Google sign-in is off.
func notEnabled() *oauthError {
	return fromAPIError(apierr.NotFound("Google OAuth broker is not enabled."))
}

// rngFailed is a failure of the operating system's random source.
func rngFailed() *oauthError { return serverError("RNG failed.") }

// fromAPIError keeps an apierr failure's status and message and picks the OAuth error code for
// its status.
func fromAPIError(e *apierr.Error) *oauthError {
	code := "invalid_request"
	switch e.Status {
	case http.StatusForbidden:
		code = "access_denied"
	case http.StatusUnauthorized:
		code = "invalid_grant"
	case http.StatusServiceUnavailable:
		code = "temporarily_unavailable"
	case http.StatusInternalServerError:
		code = "server_error"
	}
	return &oauthError{status: e.Status, code: code, description: e.Message}
}

// asOAuthError turns any error into the failure the client sees; one that is neither an
// oauthError nor an apierr.Error is classified (and logged) by apierr.Classify.
func asOAuthError(err error, log *slog.Logger) *oauthError {
	var oe *oauthError
	if errors.As(err, &oe) {
		return oe
	}
	return fromAPIError(apierr.Classify(err, log))
}

func writeOAuthError(w http.ResponseWriter, e *oauthError) {
	httpx.WriteJSON(w, e.status, map[string]string{"error": e.code, "error_description": e.description})
}

// answer writes err, if any, as an OAuth failure. A handler whose work wrote its response
// returns nil to answer.
func (b *Broker) answer(w http.ResponseWriter, err error) error {
	if err != nil {
		writeOAuthError(w, asOAuthError(err, b.log()))
	}
	return nil
}
