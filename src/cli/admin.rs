//! `myllra admin`: people, agents, keys and redaction, with the admin token.

use std::io::IsTerminal;

use crate::api::{
    AdminSessionsQuery, AuditQuery, CreateAgentRequest, CreateKeyRequest, CreatePersonRequest,
    GoogleLinkRequest, MergePersonRequest, SetDefaultAgentRequest,
};
use crate::cli::client::Client;
use crate::cli::config::{self, Env};
use crate::cli::{
    AdminCommand, AgentCommand, AuditCommand, Fail, Global, KeyCommand, Outcome, PersonCommand,
    Result, emit, emit_json, note, render, show_done, show_reply,
};

/// A client with the admin token. The token comes only from `MYLLRA_ADMIN_TOKEN`.
fn admin_client(global: &Global, env: Env<'_>) -> Result<Client> {
    let target = config::admin_target(global.url.as_deref(), env).map_err(Fail)?;
    let session = config::session(global.session.as_deref(), env);
    Ok(Client::new(&target.url, &target.token, &session)?)
}

fn non_empty(value: Option<String>) -> Option<String> {
    value.filter(|v| !v.is_empty())
}

pub(crate) async fn run(global: &Global, env: Env<'_>, command: AdminCommand) -> Result<Outcome> {
    let client = admin_client(global, env)?;
    match command {
        AdminCommand::Person(PersonCommand::Add {
            handle,
            name,
            email,
            partner_org,
        }) => {
            let request = CreatePersonRequest {
                handle,
                name,
                email: non_empty(email),
                partner_org: non_empty(partner_org),
            };
            let reply = client.admin_create_person(&request).await;
            show_reply(global, reply, |r| {
                format!(
                    "made person {} ({})\n",
                    render::clean_line(&r.person.handle),
                    render::clean_line(&r.person.name)
                )
            })
        }
        AdminCommand::Person(PersonCommand::List) => {
            let reply = client.admin_persons().await;
            show_reply(global, reply, |who| render::persons(&who.persons))
        }
        AdminCommand::Person(PersonCommand::GoogleLink { person, replace }) => {
            let stdin = std::io::stdin();
            if stdin.is_terminal() {
                note("Enter the person's one-time Google link code.");
            }
            let mut code = String::new();
            stdin
                .read_line(&mut code)
                .map_err(|err| Fail(format!("could not read the Google link code: {err}")))?;
            let code = code.trim().to_owned();
            if code.is_empty() {
                return Err(Fail("the Google link code is empty".into()));
            }
            client
                .admin_google_link_person(&person, &GoogleLinkRequest { code, replace })
                .await?;
            show_done(
                global,
                format!(
                    "linked Google sign-in for {}\n",
                    render::clean_line(&person)
                ),
            )
        }
        AdminCommand::Person(PersonCommand::DefaultAgent { person, agent }) => {
            let reply = client
                .admin_set_default_agent(&person, &SetDefaultAgentRequest { agent })
                .await;
            show_reply(global, reply, |r| {
                format!(
                    "default agent for {} is now {}\n",
                    render::clean_line(&r.person.handle),
                    render::clean_line(r.person.default_agent.as_deref().unwrap_or("-"))
                )
            })
        }
        AdminCommand::Person(PersonCommand::Merge {
            from,
            into,
            default_agent,
        }) => {
            let reply = client
                .admin_merge_person(
                    &from,
                    &MergePersonRequest {
                        into,
                        default_agent: non_empty(default_agent),
                    },
                )
                .await;
            show_reply(global, reply, |r| {
                format!(
                    "merged {} into {} (moved {} agent(s), default: {})\n",
                    render::clean_line(&r.merged_from),
                    render::clean_line(&r.person.handle),
                    r.moved_agents.len(),
                    render::clean_line(r.person.default_agent.as_deref().unwrap_or("-")),
                )
            })
        }
        AdminCommand::Agent(AgentCommand::Add {
            handle,
            owner,
            name,
            kind,
            description,
            is_default,
            scopes,
            expires_in,
        }) => {
            let expires_at = expires_in.map(|secs| {
                chrono::Utc::now()
                    + chrono::Duration::seconds(i64::try_from(secs).unwrap_or(i64::MAX / 2))
            });
            let request = CreateAgentRequest {
                handle,
                owner,
                name: non_empty(name),
                kind: non_empty(kind),
                description: non_empty(description),
                is_default: is_default.then_some(true),
                scopes: (!scopes.is_empty()).then_some(scopes),
                expires_at,
            };
            let reply = client.admin_create_agent(&request).await;
            show_reply(global, reply, |r| {
                format!(
                    "made agent {} for {}\n",
                    render::clean_line(&r.agent.handle),
                    render::clean_line(&r.agent.owner)
                )
            })
        }
        AdminCommand::Agent(AgentCommand::Rm { handle }) => {
            client.admin_remove_agent(&handle).await?;
            show_done(
                global,
                format!(
                    "removed agent {} and revoked its keys\n",
                    render::clean_line(&handle)
                ),
            )
        }
        AdminCommand::Key(KeyCommand::Add {
            agent,
            label,
            expires_in,
            gate_approval,
        }) => {
            let expires_at = expires_in.map(|secs| {
                chrono::Utc::now()
                    + chrono::Duration::seconds(i64::try_from(secs).unwrap_or(i64::MAX / 2))
            });
            let request = CreateKeyRequest {
                label: non_empty(label),
                expires_at,
            };
            let reply = if gate_approval {
                client
                    .admin_create_gate_approval_key(&agent, &request)
                    .await
            } else {
                client.admin_create_key(&agent, &request).await
            };
            if global.json {
                return show_reply(global, reply, |_| String::new());
            }
            let reply = reply?;
            let key = &reply.value.key;
            let secret = reply.value.secret.as_deref().ok_or_else(|| {
                Fail(format!("the server made key {} but sent no secret", key.id))
            })?;
            note(&format!(
                "Made key {} for {}. It is below and is shown only this once. \
                 The agent saves it with: myllra login --url URL (the key on standard input).",
                key.id,
                render::clean_line(&key.agent)
            ));
            // Alone on its line, so that key=$(myllra admin key add ...) gets just the key.
            emit(&format!("{}\n", render::clean_line(secret)))?;
            Ok(Outcome::Done)
        }
        AdminCommand::Key(KeyCommand::List { agent }) => {
            let reply = client.admin_keys(&agent).await;
            show_reply(global, reply, |r| render::keys(&r.keys))
        }
        AdminCommand::Key(KeyCommand::Revoke { id }) => {
            client.admin_revoke_key(id).await?;
            show_done(global, format!("revoked key {id}\n"))
        }
        AdminCommand::Redact { id } => {
            client.admin_redact(id).await?;
            show_done(global, format!("redacted {id}\n"))
        }
        AdminCommand::ReleaseLease { id } => {
            client.admin_release_lease(id).await?;
            show_done(global, format!("released lease {id}\n"))
        }
        AdminCommand::Sessions { agent, limit } => {
            let reply = client
                .admin_sessions(&AdminSessionsQuery { agent, limit })
                .await;
            show_reply(global, reply, render::admin_sessions)
        }
        AdminCommand::Audit {
            command: Some(AuditCommand::Verify),
            ..
        } => {
            let reply = client.admin_audit_verify().await?;
            if global.json {
                emit_json(&reply.body)?;
            } else {
                emit(&render::audit_verify(&reply.value))?;
            }
            match &reply.value.broken {
                Some(b) => Err(Fail(format!(
                    "the audit log's hash chain breaks at seq {} (id {})",
                    b.seq, b.id
                ))),
                None => Ok(Outcome::Done),
            }
        }
        AdminCommand::Audit {
            actor,
            command: None,
        } => {
            let reply = client.admin_audit(&AuditQuery { actor }).await;
            show_reply(global, reply, render::audit_entries)
        }
    }
}
