//! The one error type of the server. Every operation returns it; REST turns it into
//! `{"error": {"code", "message"}}` and the MCP layer into a tool result with `isError`.

use axum::http::{HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};

use crate::api::{Claim, ErrorBody, ErrorDetail, code};

#[derive(Debug, Clone)]
pub struct ApiError {
    pub status: StatusCode,
    /// One of the words in [`crate::api::code`].
    pub code: &'static str,
    /// One sentence for the reader. Never holds a key, a token or a message's text.
    pub message: String,
    /// With `claimed`, `already_done` and `awaiting_person`: the claim that stands in the way.
    pub claim: Option<Box<Claim>>,
    /// With `rate_limited`: whole seconds until a retry can pass.
    pub retry_after: Option<u64>,
}

pub type ApiResult<T> = Result<T, ApiError>;

impl ApiError {
    fn new(status: StatusCode, code: &'static str, message: impl Into<String>) -> Self {
        Self {
            status,
            code,
            message: message.into(),
            claim: None,
            retry_after: None,
        }
    }

    pub fn invalid(message: impl Into<String>) -> Self {
        Self::new(StatusCode::BAD_REQUEST, code::INVALID, message)
    }

    pub fn unauthorized(message: impl Into<String>) -> Self {
        Self::new(StatusCode::UNAUTHORIZED, code::UNAUTHORIZED, message)
    }

    pub fn forbidden(message: impl Into<String>) -> Self {
        Self::new(StatusCode::FORBIDDEN, code::FORBIDDEN, message)
    }

    pub fn not_found(message: impl Into<String>) -> Self {
        Self::new(StatusCode::NOT_FOUND, code::NOT_FOUND, message)
    }

    pub fn conflict(message: impl Into<String>) -> Self {
        Self::new(StatusCode::CONFLICT, code::CONFLICT, message)
    }

    pub fn claimed(claim: Claim) -> Self {
        let mut err = Self::new(
            StatusCode::CONFLICT,
            code::CLAIMED,
            format!(
                "Agent {} holds this ask until {}; wait for it to run out or pick another ask.",
                claim.agent,
                claim.expires_at.format("%Y-%m-%d %H:%M:%SZ")
            ),
        );
        err.claim = Some(Box::new(claim));
        err
    }

    pub fn already_done(claim: Claim) -> Self {
        let mut err = Self::new(
            StatusCode::CONFLICT,
            code::ALREADY_DONE,
            "This ask is already done; read its outcome instead.",
        );
        err.claim = Some(Box::new(claim));
        err
    }

    /// 409 `awaiting_person`: an agent answered this ask, and it waits for a person it names to
    /// ack it in `/portal`. `persons` are their handles.
    pub fn awaiting_person(claim: Claim, persons: &[String]) -> Self {
        let whom = if persons.is_empty() {
            "the person it names".to_owned()
        } else {
            persons
                .iter()
                .map(|p| format!("@{p}"))
                .collect::<Vec<_>>()
                .join(" or ")
        };
        let answer = claim
            .answer_id
            .map(|id| format!(" in message {id}"))
            .unwrap_or_default();
        let mut err = Self::new(
            StatusCode::CONFLICT,
            code::AWAITING_PERSON,
            format!(
                "Agent {} already answered this ask{answer}; it waits for {whom} to ack it in /portal. \
                 Nothing more to do here; post a reply if you have more to add.",
                claim.agent
            ),
        );
        err.claim = Some(Box::new(claim));
        err
    }

    /// 409 `already_done`, with no claim: a person acked the ask in `/portal` before any agent
    /// answered it.
    pub fn closed_by_person(person: &str) -> Self {
        Self::new(
            StatusCode::CONFLICT,
            code::ALREADY_DONE,
            format!(
                "@{person} acked this ask in /portal, which closed it; read its thread instead."
            ),
        )
    }

    pub fn not_an_ask() -> Self {
        Self::new(
            StatusCode::CONFLICT,
            code::NOT_AN_ASK,
            "This message is not an open ask; only a message posted as an ask can be claimed or done.",
        )
    }

    pub fn too_large() -> Self {
        Self::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            code::TOO_LARGE,
            "The body is larger than 64 KiB; send less.",
        )
    }

    pub fn secret_in_text(shape: &str) -> Self {
        Self::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            code::SECRET_IN_TEXT,
            format!(
                "The text holds what looks like a secret ({shape}); take it out and post again."
            ),
        )
    }

    pub fn gate_blocked(reasons: &[String]) -> Self {
        let summary = if reasons.is_empty() {
            "policy violation".to_owned()
        } else {
            reasons.join(", ")
        };
        Self::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            code::GATE_BLOCKED,
            format!(
                "The partner outbound gate blocked this message ({summary}); the event has been logged."
            ),
        )
    }

    pub fn gate_review_required(message: impl Into<String>) -> Self {
        Self::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            code::GATE_REVIEW_REQUIRED,
            message,
        )
    }

    pub fn leased(message: impl Into<String>) -> Self {
        Self::new(StatusCode::CONFLICT, code::LEASED, message)
    }

    pub fn chain_refused(message: impl Into<String>) -> Self {
        Self::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            code::CHAIN_REFUSED,
            message,
        )
    }

    pub fn rate_limited(retry_after: u64) -> Self {
        let mut err = Self::new(
            StatusCode::TOO_MANY_REQUESTS,
            code::RATE_LIMITED,
            format!("Too many posts in the last minute; try again in {retry_after} seconds."),
        );
        err.retry_after = Some(retry_after);
        err
    }

    pub fn internal() -> Self {
        Self::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            code::INTERNAL,
            "The server failed; try again, and tell the operator if it keeps failing.",
        )
    }

    pub fn unavailable(message: impl Into<String>) -> Self {
        Self::new(StatusCode::SERVICE_UNAVAILABLE, code::UNAVAILABLE, message)
    }

    pub fn body(&self) -> ErrorBody {
        ErrorBody {
            error: ErrorDetail {
                code: self.code.to_owned(),
                message: self.message.clone(),
                claim: self.claim.as_deref().cloned(),
            },
        }
    }
}

impl std::fmt::Display for ApiError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}: {}", self.code, self.message)
    }
}

impl std::error::Error for ApiError {}

/// A database that cannot be reached is 503 `unavailable`, so a client knows to try again later;
/// any other database failure is the server's fault, 500. The cause goes to the log, not to the
/// caller.
impl From<sqlx::Error> for ApiError {
    fn from(err: sqlx::Error) -> Self {
        if is_unreachable(&err) {
            tracing::warn!(error = %err, "the database cannot be reached");
            Self::unavailable("The database cannot be reached just now; try again shortly.")
        } else {
            tracing::error!(error = %err, "database call failed");
            Self::internal()
        }
    }
}

/// No free connection in time, a pool that is shut, or a broken or refused connection.
fn is_unreachable(err: &sqlx::Error) -> bool {
    matches!(
        err,
        sqlx::Error::PoolTimedOut
            | sqlx::Error::PoolClosed
            | sqlx::Error::Io(_)
            | sqlx::Error::Tls(_)
            | sqlx::Error::WorkerCrashed
    )
}

impl IntoResponse for ApiError {
    fn into_response(self) -> Response {
        let mut response = (self.status, axum::Json(self.body())).into_response();
        if let Some(seconds) = self.retry_after {
            response
                .headers_mut()
                .insert(header::RETRY_AFTER, HeaderValue::from(seconds));
        }
        response
    }
}

/// Whether a database error is a broken unique constraint, such as a name that is taken.
pub fn is_unique_violation(err: &sqlx::Error) -> bool {
    matches!(err, sqlx::Error::Database(db) if db.code().as_deref() == Some("23505"))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn status_of(err: sqlx::Error) -> (StatusCode, &'static str) {
        let api = ApiError::from(err);
        (api.status, api.code)
    }

    #[test]
    fn an_unreachable_database_is_503() {
        let unavailable = (StatusCode::SERVICE_UNAVAILABLE, code::UNAVAILABLE);
        assert_eq!(status_of(sqlx::Error::PoolTimedOut), unavailable);
        assert_eq!(status_of(sqlx::Error::PoolClosed), unavailable);
        let refused = std::io::Error::new(std::io::ErrorKind::ConnectionRefused, "refused");
        assert_eq!(status_of(sqlx::Error::Io(refused)), unavailable);
        assert_eq!(status_of(sqlx::Error::WorkerCrashed), unavailable);
    }

    #[test]
    fn other_database_failures_are_500() {
        let internal = (StatusCode::INTERNAL_SERVER_ERROR, code::INTERNAL);
        assert_eq!(status_of(sqlx::Error::RowNotFound), internal);
        assert_eq!(status_of(sqlx::Error::Protocol("odd".into())), internal);
    }

    #[test]
    fn the_body_carries_code_message_and_claim() {
        let body = ApiError::not_an_ask().body();
        assert_eq!(body.error.code, "not_an_ask");
        assert!(body.error.claim.is_none());
    }
}
