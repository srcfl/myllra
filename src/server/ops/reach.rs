//! Reaching the agents and people a post names, whatever channel it is in. SPEC.md, "Reaching a
//! person", gives the rules.
//!
//! `@agent`, `@person` and `to_person` reach their agent through `wait` only when that agent may
//! see the channel. When it may not, the post still goes where it was written, and the server
//! writes one copy into the own channel of the person the agent belongs to, addressed to exactly
//! that agent, marked with `relayed_from`. Never across organisations: a copy to a partner would go
//! around the outbound gate.

use sqlx::{PgConnection, PgPool};

use crate::api::{Relayed, Unreachable, UnreachableReason};

use super::super::auth::Caller;
use super::super::error::ApiResult;
use super::super::rules;
use super::chain;
use super::write::{self, Mentions, NewAuthor, NewMessage};

/// The most own channels one post is copied into. A post that names more reaches the rest only
/// where they can see it; the sender hears who they are (`too_many`).
pub const MAX_COPIES: usize = 8;

#[derive(sqlx::FromRow)]
struct PersonRow {
    id: i64,
    handle: String,
    /// Of the host organisation: an ask that names them waits for them in `/portal`.
    host: bool,
    default_agent_id: Option<i64>,
    /// Live agents, oldest first.
    live_agents: Vec<i64>,
}

#[derive(sqlx::FromRow)]
struct AgentRow {
    id: i64,
    handle: String,
    person: String,
    partner_org_id: Option<i64>,
    partner_org: Option<String>,
    sees: bool,
    own_channel_id: Option<i64>,
    own_channel: Option<String>,
}

/// One name the post reaches through some agents: an `@agent`, the agent `to_person` picked, or
/// an `@person` with the agents a mention of them reaches (as `wait` decides it).
struct Need {
    named: String,
    agent_ids: Vec<i64>,
    routed: bool,
}

/// One copy for one person's own channel.
struct Copy {
    person: String,
    own_channel_id: i64,
    own_channel: String,
    agents: Vec<(i64, String)>,
}

/// What a post will do about the names it holds, worked out before it is written.
#[derive(Default)]
pub struct Plan {
    /// Names nothing reaches, with why.
    pub unreachable: Vec<Unreachable>,
    /// Set when the agent `to_person` picked is one of them: then the post is refused.
    pub routed_unreachable: Option<Unreachable>,
    copies: Vec<Copy>,
}

impl Plan {
    fn unreachable(&mut self, need: &Need, reason: UnreachableReason, detail: String) {
        let entry = Unreachable {
            handle: need.named.clone(),
            reason,
            detail,
        };
        if need.routed && self.routed_unreachable.is_none() {
            self.routed_unreachable = Some(entry.clone());
        }
        if !self.unreachable.iter().any(|u| u.handle == entry.handle) {
            self.unreachable.push(entry);
        }
    }

    /// Whether a copy for this own channel is planned already, or one more may be.
    fn has_room_for(&self, own_channel_id: i64) -> bool {
        self.copies.len() < MAX_COPIES
            || self
                .copies
                .iter()
                .any(|c| c.own_channel_id == own_channel_id)
    }

    fn relay(&mut self, agent: &AgentRow, own_channel_id: i64, own_channel: &str) {
        let at = match self
            .copies
            .iter()
            .position(|c| c.own_channel_id == own_channel_id)
        {
            Some(at) => at,
            None => {
                self.copies.push(Copy {
                    person: agent.person.clone(),
                    own_channel_id,
                    own_channel: own_channel.to_owned(),
                    agents: Vec::new(),
                });
                self.copies.len() - 1
            }
        };
        let copy = &mut self.copies[at];
        if !copy.agents.iter().any(|(id, _)| *id == agent.id) {
            copy.agents.push((agent.id, agent.handle.clone()));
        }
    }
}

/// Works out, for a post by `caller` in channel `channel_id` (named `channel`), which of the
/// names in `mentions` and the agent `routed` (from `to_person`) the post reaches as it is, which
/// need a copy in their person's own channel, and which nothing reaches. `ask` says whether the
/// post is an ask, which still reaches a person of the host organisation through `/portal`.
pub async fn plan(
    db: &PgPool,
    caller: &Caller,
    channel_id: i64,
    channel: &str,
    mentions: &Mentions,
    routed: Option<i64>,
    ask: bool,
) -> ApiResult<Plan> {
    let mut plan = Plan::default();
    let mut needs: Vec<Need> = Vec::new();
    for &id in &mentions.agent_ids {
        if !needs.iter().any(|n| n.agent_ids == [id]) {
            needs.push(Need {
                named: String::new(),
                agent_ids: vec![id],
                routed: routed == Some(id),
            });
        }
    }
    if let Some(id) = routed
        && !mentions.agent_ids.contains(&id)
    {
        needs.push(Need {
            named: String::new(),
            agent_ids: vec![id],
            routed: true,
        });
    }
    if !mentions.person_ids.is_empty() {
        let persons: Vec<PersonRow> = sqlx::query_as(
            "select p.id, p.handle, (p.partner_org_id is null) as host, p.default_agent_id,
                    array(select a.id from agents a
                           where a.owner_id = p.id and a.removed_at is null
                             and (a.expires_at is null or a.expires_at > now())
                           order by a.id) as live_agents
               from persons p
              where p.id = any($1)",
        )
        .bind(&mentions.person_ids)
        .fetch_all(db)
        .await?;
        for &id in &mentions.person_ids {
            let Some(p) = persons.iter().find(|p| p.id == id) else {
                continue;
            };
            // The agents `wait` hands a mention of this person to: the default agent, or every
            // agent when the person has none.
            let (agent_ids, gone) = match p.default_agent_id {
                Some(d) if p.live_agents.contains(&d) => (vec![d], false),
                Some(_) => (Vec::new(), true),
                None => (p.live_agents.clone(), false),
            };
            let need = Need {
                named: p.handle.clone(),
                agent_ids,
                routed: false,
            };
            if need.agent_ids.is_empty() {
                let handle = &p.handle;
                let detail = match (ask && p.host, gone) {
                    (true, true) => format!(
                        "The default agent of @{handle} is gone, so no agent got this; the ask \
                         waits for them in /portal, where they can also pick another agent."
                    ),
                    (true, false) => format!(
                        "@{handle} has no live agent, so no agent got this; the ask waits for \
                         them in /portal."
                    ),
                    (false, true) => format!(
                        "The default agent of @{handle} is gone, so nothing reached them; they \
                         can pick another in /portal."
                    ),
                    (false, false) => format!(
                        "@{handle} has no live agent, so nothing reached them; they can make one \
                         in /portal."
                    ),
                };
                plan.unreachable(&need, UnreachableReason::NoAgent, detail);
                continue;
            }
            needs.push(need);
        }
    }
    if needs.is_empty() {
        return Ok(plan);
    }

    let mut ids: Vec<i64> = needs
        .iter()
        .flat_map(|n| n.agent_ids.iter().copied())
        .collect();
    ids.sort_unstable();
    ids.dedup();
    let agents: Vec<AgentRow> = sqlx::query_as(
        "select a.id, a.handle, p.handle as person, p.partner_org_id, po.slug as partner_org,
                agent_can_see_channel(a.id, a.owner_id, ch.id, ch.kind, ch.owner_id, ch.restricted)
                    as sees,
                oc.id as own_channel_id, oc.name as own_channel
           from agents a
           join persons p on p.id = a.owner_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels ch on ch.id = $2
           left join channels oc on oc.owner_id = p.id and oc.kind = 'own'
          where a.id = any($1)",
    )
    .bind(&ids)
    .bind(channel_id)
    .fetch_all(db)
    .await?;

    // The agent `to_person` picked comes first, so the cap on copies never refuses the post.
    needs.sort_by_key(|n| !n.routed);
    for mut need in needs {
        let found: Vec<&AgentRow> = need
            .agent_ids
            .iter()
            .filter_map(|id| agents.iter().find(|a| a.id == *id))
            .collect();
        let Some(first) = found.first() else {
            continue;
        };
        if need.named.is_empty() {
            need.named = first.handle.clone();
        }
        // The caller sees the channel it posts in, so its own agent is never relayed to. For a
        // person with no default agent, one of their agents that sees the post is enough.
        if found.iter().any(|a| a.sees || a.id == caller.agent_id) {
            continue;
        }
        // A copy never crosses from one organisation to another: that would go around the
        // gate. Within one partner organisation it is as within the host's.
        if first.partner_org_id != caller.partner_org_id {
            let detail = match &first.partner_org {
                Some(org) => format!(
                    "@{} belongs to the partner organisation {org} and cannot see #{channel}; \
                     the server never relays to a partner. Write in partner:{org}, where the \
                     gate is.",
                    need.named
                ),
                None => format!(
                    "@{} is not of your organisation and cannot see #{channel}; the server \
                     relays only within one organisation.",
                    need.named
                ),
            };
            plan.unreachable(&need, UnreachableReason::PartnerOrg, detail);
            continue;
        }
        if let Some(own) = first.own_channel_id
            && !plan.has_room_for(own)
        {
            let detail = format!(
                "The server copies one post into at most {MAX_COPIES} own channels, and this one \
                 named more; @{} cannot see #{channel}, so write to them in a post of their own.",
                need.named
            );
            plan.unreachable(&need, UnreachableReason::TooMany, detail);
            continue;
        }
        for agent in found {
            match (agent.own_channel_id, agent.own_channel.as_deref()) {
                (Some(id), Some(name)) => plan.relay(agent, id, name),
                _ => {
                    let detail = format!(
                        "@{} cannot see #{channel}, and @{} has no own channel to pass it on in.",
                        agent.handle, agent.person
                    );
                    plan.unreachable(&need, UnreachableReason::NoAgent, detail);
                }
            }
        }
    }
    Ok(plan)
}

/// Writes the plan's copies of message `original` (text `text`, in `channel`), in the same
/// transaction as the original. Each copy is addressed to its agents and to no one else.
pub async fn write_copies(
    conn: &mut PgConnection,
    plan: &Plan,
    caller: &Caller,
    channel: &str,
    original: i64,
    text: &str,
) -> ApiResult<Vec<Relayed>> {
    let mut relayed = Vec::with_capacity(plan.copies.len());
    for copy in &plan.copies {
        let names: Vec<String> = copy.agents.iter().map(|(_, h)| format!("@{h}")).collect();
        let sender = &caller.handle;
        let body = rules::cut(format!(
            "{} [relayed from #{channel} message {original} by @{sender}; the original is not \
             visible to you; if you answer, name @{sender}] {text}",
            names.join(" ")
        ));
        let new = NewMessage {
            channel_id: copy.own_channel_id,
            author: NewAuthor::Agent {
                agent_id: caller.agent_id,
                session: caller.session.clone(),
            },
            text: body,
            reply_to: None,
            ask: false,
            mentions: Mentions {
                agent_ids: copy.agents.iter().map(|(id, _)| *id).collect(),
                ..Mentions::default()
            },
            client_id: None,
            dedup_key: None,
            untrusted_external: false,
            chain: chain::Link::default(),
            relayed_from: Some(original),
        };
        let Some(id) = write::insert(conn, &new).await? else {
            continue;
        };
        relayed.push(Relayed {
            person: copy.person.clone(),
            agents: copy.agents.iter().map(|(_, h)| h.clone()).collect(),
            channel: copy.own_channel.clone(),
            message_id: id,
        });
    }
    Ok(relayed)
}
