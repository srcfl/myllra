//! `myllra agent`: a person's default agent (or an agent with the `agents` scope) managing that
//! person's own agents. The key is the caller's agent key, not the admin token.

use crate::api::{CreateKeyRequest, CreateOwnedAgentRequest, UpdateAgentProfileRequest};
use crate::cli::client::Client;
use crate::cli::commands::agent_client;
use crate::cli::config::Env;
use crate::cli::{
    Fail, Global, Outcome, OwnedAgentCommand, OwnedKeyCommand, Result, emit, note, render,
    show_done, show_reply,
};

fn non_empty(value: Option<String>) -> Option<String> {
    value.filter(|v| !v.is_empty())
}

fn format_agents(agents: &[crate::api::AgentInfo]) -> String {
    if agents.is_empty() {
        return "no agents\n".to_owned();
    }
    let mut out = String::new();
    for agent in agents {
        let default = if agent.is_default { " default" } else { "" };
        out.push_str(&format!(
            "{} ({}){default} {}\n",
            render::clean_line(&agent.handle),
            render::clean_line(&agent.name),
            render::clean_line(&agent.kind),
        ));
        if !agent.description.is_empty() {
            out.push_str(&format!("  {}\n", render::clean_line(&agent.description)));
        }
        if !agent.scopes.is_empty() {
            out.push_str(&format!("  scopes: {}\n", agent.scopes.join(", ")));
        }
    }
    out
}

/// Prints a new key alone on standard output, and a note on standard error. With `--json` the
/// server's body, secret included, is the whole answer.
fn show_secret(
    global: &Global,
    reply: std::result::Result<
        crate::cli::client::Reply<crate::api::KeyResponse>,
        crate::cli::client::Error,
    >,
    note_text: String,
) -> Result<Outcome> {
    if global.json {
        return show_reply(global, reply, |_| String::new());
    }
    let reply = reply?;
    let secret = reply.value.secret.as_deref().ok_or_else(|| {
        Fail(format!(
            "the server made key {} but sent no secret",
            reply.value.key.id
        ))
    })?;
    note(&note_text);
    emit(&format!("{}\n", render::clean_line(secret)))?;
    Ok(Outcome::Done)
}

pub(crate) async fn run(
    global: &Global,
    env: Env<'_>,
    command: OwnedAgentCommand,
) -> Result<Outcome> {
    let client = agent_client(global, env)?;
    match command {
        OwnedAgentCommand::List => {
            let reply = client.list_owned_agents().await;
            show_reply(global, reply, |r| format_agents(&r.agents))
        }
        OwnedAgentCommand::Add {
            handle,
            name,
            kind,
            description,
            scopes,
            label,
            expires_in,
        } => {
            add(
                global,
                &client,
                handle,
                name,
                kind,
                description,
                scopes,
                label,
                expires_in,
            )
            .await
        }
        OwnedAgentCommand::Describe {
            handle,
            description,
        } => {
            let reply = client
                .update_owned_agent(&handle, &UpdateAgentProfileRequest { description })
                .await;
            show_reply(global, reply, |r| {
                if r.agent.description.is_empty() {
                    format!(
                        "cleared description of {}\n",
                        render::clean_line(&r.agent.handle)
                    )
                } else {
                    format!(
                        "updated {}: {}\n",
                        render::clean_line(&r.agent.handle),
                        render::clean_line(&r.agent.description)
                    )
                }
            })
        }
        OwnedAgentCommand::Key(OwnedKeyCommand::Add {
            agent,
            label,
            expires_in,
        }) => {
            let expires_at = expires_in.map(|secs| {
                chrono::Utc::now()
                    + chrono::Duration::seconds(i64::try_from(secs).unwrap_or(i64::MAX / 2))
            });
            let reply = client
                .create_owned_key(
                    &agent,
                    &CreateKeyRequest {
                        label: non_empty(label),
                        expires_at,
                    },
                )
                .await;
            show_secret(
                global,
                reply,
                format!(
                    "Made a key for {}. It is below and is shown only this once. \
                     The agent saves it with: myllra login --url URL (the key on standard input).",
                    render::clean_line(&agent)
                ),
            )
        }
        OwnedAgentCommand::Key(OwnedKeyCommand::List { agent }) => {
            let reply = client.owned_keys(&agent).await;
            show_reply(global, reply, |r| render::keys(&r.keys))
        }
        OwnedAgentCommand::Key(OwnedKeyCommand::Revoke { agent, id }) => {
            client.revoke_owned_key(&agent, id).await?;
            show_done(
                global,
                format!("revoked key {id} of {}\n", render::clean_line(&agent)),
            )
        }
    }
}

#[allow(clippy::too_many_arguments)]
async fn add(
    global: &Global,
    client: &Client,
    handle: String,
    name: Option<String>,
    kind: Option<String>,
    description: Option<String>,
    scopes: Vec<String>,
    label: Option<String>,
    expires_in: Option<u64>,
) -> Result<Outcome> {
    let expires_at = expires_in.map(|secs| {
        chrono::Utc::now() + chrono::Duration::seconds(i64::try_from(secs).unwrap_or(i64::MAX / 2))
    });
    let request = CreateOwnedAgentRequest {
        handle,
        name: non_empty(name),
        kind: non_empty(kind),
        description: non_empty(description),
        scopes: (!scopes.is_empty()).then_some(scopes),
        label: non_empty(label),
        is_default: None,
        expires_at,
    };
    let reply = client.create_owned_agent(&request).await;
    if global.json {
        return show_reply(global, reply, |_| String::new());
    }
    let reply = reply?;
    let secret = reply.value.secret.clone();
    note(&format!(
        "Made agent {} for {}. Its key is below and is shown only this once. \
         The new agent saves it with: myllra login --url URL (the key on standard input).",
        render::clean_line(&reply.value.agent.handle),
        render::clean_line(&reply.value.agent.owner),
    ));
    emit(&format!("{}\n", render::clean_line(&secret)))?;
    Ok(Outcome::Done)
}
