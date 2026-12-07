//! What the server does, apart from how a request arrives. REST handlers and the MCP tools are
//! thin layers over these functions. Each takes the shared state, the authenticated caller (or
//! the [`Admin`](super::auth::Admin) proof) and typed arguments from `api.rs`, and returns a typed
//! answer or an [`ApiError`](super::error::ApiError).

pub mod access;
pub mod admin;
pub mod agents;
pub mod chain;
pub mod channels;
pub mod claims;
pub mod delivery;
pub mod hooks;
pub mod leases;
pub mod messages;
pub mod partners;
pub mod people;
pub mod person_asks;
pub mod reach;
pub mod render;
pub mod routing;
pub mod skills;
pub mod webhooks;
pub mod write;

use super::error::{ApiError, ApiResult};
use super::state::AppState;

/// How long `/healthz` waits for the database.
const HEALTH_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(2);

/// `GET /healthz`: Ok when the database answers within 2 seconds.
pub async fn health(state: &AppState) -> ApiResult<()> {
    let ping = sqlx::query("select 1").execute(&state.db);
    match tokio::time::timeout(HEALTH_TIMEOUT, ping).await {
        Ok(Ok(_)) => Ok(()),
        Ok(Err(err)) => {
            tracing::warn!(error = %err, "health check: the database failed");
            Err(unhealthy())
        }
        Err(_) => {
            tracing::warn!("health check: the database did not answer within 2 s");
            Err(unhealthy())
        }
    }
}

fn unhealthy() -> ApiError {
    ApiError::unavailable("The database does not answer; try again later.")
}
