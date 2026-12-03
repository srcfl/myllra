//! One Postgres `LISTEN` per process. Each notification on `myller_messages` wakes every `wait`
//! this process holds; the waiters then look in the database themselves.

use std::time::Duration;

use sqlx::postgres::PgListener;
use tokio::sync::watch;
use tokio::task::JoinHandle;

use super::state::{WakeSignal, stopped};

/// The channel the `messages_notify` trigger sends on.
pub const CHANNEL: &str = "myller_messages";

/// Connects and starts listening. `start` calls this before it returns, so no message posted
/// after the server is up can slip past the waiters. The listener has a connection of its own,
/// outside the pool that serves requests, and opens a new one when that drops.
pub async fn listen(database_url: &str) -> Result<PgListener, sqlx::Error> {
    let mut listener = PgListener::connect(database_url).await?;
    listener.listen(CHANNEL).await?;
    Ok(listener)
}

/// Runs until `shutdown` turns true.
pub fn spawn(
    mut listener: PgListener,
    wake: watch::Sender<WakeSignal>,
    mut shutdown: watch::Receiver<bool>,
) -> JoinHandle<()> {
    tokio::spawn(async move {
        loop {
            tokio::select! {
                () = stopped(&mut shutdown) => break,
                got = listener.try_recv() => match got {
                    Ok(Some(notification)) => {
                        let latest_id = notification
                            .payload()
                            .trim()
                            .parse::<i64>()
                            .unwrap_or(i64::MAX);
                        bump(&wake, latest_id);
                    }
                    Ok(None) => {
                        // The connection dropped and notifications may be lost: wake everyone
                        // so they look again. The next call connects anew.
                        tracing::warn!("lost the LISTEN connection; connecting again");
                        bump(&wake, i64::MAX);
                    }
                    Err(err) => {
                        tracing::warn!(error = %err, "LISTEN failed; trying again in 1 s");
                        bump(&wake, i64::MAX);
                        tokio::select! {
                            () = stopped(&mut shutdown) => break,
                            () = tokio::time::sleep(Duration::from_secs(1)) => {}
                        }
                    }
                },
            }
        }
    })
}

fn bump(wake: &watch::Sender<WakeSignal>, latest_id: i64) {
    wake.send_modify(|sig| {
        sig.seq = sig.seq.wrapping_add(1);
        sig.latest_id = if latest_id == i64::MAX || sig.latest_id == i64::MAX {
            latest_id
        } else {
            sig.latest_id.max(latest_id)
        };
    });
}
