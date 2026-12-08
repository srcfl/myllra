//! Person-first smart routing, per-person default fallback bots, and routing feedback.
//!
//! Callers address a human (`viktor`, `fredrik`) and an intent (`testby-projektet`). The
//! router scores that person's live agents by active skills, handle/name, description, and skill
//! `about`, falls back cleanly to the person's default agent when uncertain or unmatched, records
//! every decision in `routing_events`, and surfaces misses for humans and self-healing agents.

use std::collections::BTreeSet;
use std::sync::atomic::Ordering;

use chrono::{DateTime, Duration, Utc};
use sqlx::PgPool;

use crate::api::{
    RouteCandidate, RouteQuery, RouteResponse, RouteStatus, RoutingEventInfo, RoutingFeedbackQuery,
    RoutingFeedbackResponse,
};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::rules::{self, MAX_READ_LIMIT, MAX_ROUTING_INTENT_CHARS};
use super::super::state::AppState;
use super::messages;

const STOP_WORDS: &[&str] = &[
    // English
    "the", "and", "for", "with", "that", "this", "from", "to", "of", "in", "on", "at", "by", "is",
    "be", "or", "an", "as", "bot", "agent", "you", "your", "me", "my", "we", "our", "it", "not",
    "if", "so", "but", "do", "can", "will", "please",
    // Like "bot" and "agent", "mcp" says how an agent connects, not what it handles: every
    // `<person>-mcp` agent is named and described with it, so a post about an MCP server must
    // not tie that agent with the specialist it is about (routing miss #24).
    "mcp", // Swedish
    "och", "att", "som", "för", "med", "till", "den", "det", "en", "ett", "på", "av", "om", "är",
    "jag", "min", "din", "vill", "ska", "kan", "har", "skicka", "hanterar",
    // Swedish pronouns and particles: a description such as "Vet du inte vem…, fråga mig" must not
    // win a route on filler words that any Swedish message carries (ask #161).
    "du", "dig", "mig", "mej", "dej", "vi", "oss", "ni", "de", "dem", "han", "hon", "sig", "mitt",
    "mina", "ditt", "dina", "sin", "sitt", "sina", "inte", "så", "men", "eller", "när", "där",
    "här", "vad", "vem", "hur", "nu", "då", "också", "bara", "gärna", "ju", "nog", "göra",
    // The rest of the pronouns: "hans" in "Han tror att du har bollen där" tied an agent whose
    // description said "hans standardbot" with the one meant (routing miss #32).
    "hans", "hennes", "honom", "henne", "deras", "dess", "vår", "våra", "vårt", "er", "era", "ert",
];

/// Words that say an agent does not take what follows them in the sentence: "Skicka inte frågor
/// hit", "Ingen strategi, ekonomi, inkorg", "not for invoices". "n't" counts as well.
const NEGATIONS: &[&str] = &[
    "inte", "ej", "ingen", "inget", "inga", "aldrig", "not", "no", "never", "nor",
];

const SCORE_THRESHOLD: i32 = 20;
const CLEAR_MARGIN: i32 = 15;
const MAX_STORED_QUERY_CHARS: usize = 120;

#[derive(Debug, Clone)]
pub struct ResolvedRoute {
    pub response: RouteResponse,
    pub target_agent_id: Option<i64>,
    pub target_person_id: Option<i64>,
}

#[derive(sqlx::FromRow)]
struct LivePersonRow {
    id: i64,
    handle: String,
    name: String,
    default_agent_id: Option<i64>,
}

#[derive(sqlx::FromRow)]
struct LiveAgentRow {
    id: i64,
    handle: String,
    name: String,
    description: String,
    last_seen_at: Option<DateTime<Utc>>,
}

#[derive(sqlx::FromRow)]
struct ActiveSkillRow {
    agent_id: i64,
    name: String,
    about: String,
}

#[derive(sqlx::FromRow)]
struct FeedbackRow {
    id: i64,
    caller: Option<String>,
    target_query: String,
    person: Option<String>,
    intent: String,
    outcome: String,
    resolved_agent: Option<String>,
    reason: String,
    created_at: DateTime<Utc>,
}

#[derive(Debug, Clone)]
struct AgentSkillData {
    name: String,
    about: String,
}

#[derive(Debug, Clone)]
struct AgentScoringInput {
    id: i64,
    handle: String,
    name: String,
    description: String,
    is_default: bool,
    active_recently: bool,
    skills: Vec<AgentSkillData>,
}

/// Normalizes a query or prose string into lowercase deduplicated alphanumeric tokens, omitting
/// `< 2`-character tokens and common Swedish/English stop-words. A word of letters and digits,
// [removed]
pub fn tokenize(text: &str) -> Vec<String> {
    let mut seen = BTreeSet::new();
    let mut out = Vec::new();
    for raw in text.split(|c: char| !c.is_alphanumeric()) {
        let lower = raw.to_lowercase();
        // [removed]
        // [removed]
        let runs = if lower.chars().any(char::is_alphabetic) && lower.chars().any(char::is_numeric)
        {
            letter_and_digit_runs(&lower)
        } else {
            Vec::new()
        };
        for token in std::iter::once(lower).chain(runs) {
            if token.chars().count() < 2 {
                continue;
            }
            if STOP_WORDS.contains(&token.as_str()) {
                continue;
            }
            if seen.insert(token.clone()) {
                out.push(token);
            }
        }
    }
    out
}

// [removed]
fn letter_and_digit_runs(word: &str) -> Vec<String> {
    let mut runs: Vec<String> = Vec::new();
    let mut last_numeric = None;
    for c in word.chars() {
        let numeric = c.is_numeric();
        if last_numeric != Some(numeric) {
            runs.push(String::new());
            last_numeric = Some(numeric);
        }
        if let Some(run) = runs.last_mut() {
            run.push(c);
        }
    }
    runs
}

/// What a description says an agent takes: each sentence up to a word that negates it. "Ingen
/// strategi, ekonomi, inkorg eller sociala medier" names what an agent does not take, so a post
/// about the inbox must not go to it; and "lyssnar inte på inkommande, utom svar i trådar" made
/// "svara" tie an agent that takes no asks with the one meant (routing miss #33). A sentence ends
/// at `.`, `!` or `?` before a space, at `;` and at a line break; a negation counts only before a
/// space, so "no-reply" negates nothing.
fn affirmed(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut word = String::new();
    let mut negated = false;
    let mut chars = text.chars().peekable();
    while let Some(c) = chars.next() {
        if c.is_alphanumeric() || c == '\'' || c == '’' {
            word.push(c);
            continue;
        }
        if !negated {
            let lower = word.to_lowercase();
            if c.is_whitespace()
                && (NEGATIONS.contains(&lower.as_str())
                    || lower.ends_with("n't")
                    || lower.ends_with("n’t"))
            {
                negated = true;
            } else {
                out.push_str(&word);
            }
        }
        word.clear();
        let sentence_end = match c {
            '.' | '!' | '?' => chars.peek().is_none_or(|n| n.is_whitespace()),
            ';' | '\n' => true,
            _ => false,
        };
        if sentence_end {
            negated = false;
        }
        out.push(c);
    }
    if !negated {
        out.push_str(&word);
    }
    out
}

/// The tokens that name the person a route is for: their handle, each word of their name, and the
/// Swedish genitive of each (`johans`). Every agent of the person carries that name, so it says
/// nothing about which of them is meant. Scored, it lifted every candidate alike, and a clear
/// winner such as 77 against 42 became 112 against 77, too close to choose (routing miss #31).
fn own_name_tokens(person_handle: &str, person_name: &str) -> BTreeSet<String> {
    let mut out = BTreeSet::new();
    for token in tokenize(person_handle)
        .into_iter()
        .chain(tokenize(person_name))
    {
        out.insert(format!("{token}s"));
        out.insert(token);
    }
    out
}

fn truncate_chars(s: &str, max_chars: usize) -> String {
    match s.char_indices().nth(max_chars) {
        Some((idx, _)) => s[..idx].to_owned(),
        None => s.to_owned(),
    }
}

fn is_stop_free_compound_match(a: &str, b: &str) -> bool {
    a != b && a.chars().count() >= 4 && b.chars().count() >= 4 && (a.contains(b) || b.contains(a))
}

/// Points one field of an agent earns: `exact` for each intent token the field holds, else
/// `compound` for a field token that contains the intent token or is contained in it. Each field
/// token earns once: "partners" and "partnership" in one post scored the word "partner" of a
/// description twice and made it a match on its own (routing miss #30).
fn score_field(
    field: &[String],
    intent_tokens: &[String],
    exact: i32,
    compound: i32,
    matched: &mut BTreeSet<String>,
) -> i32 {
    let mut earned: BTreeSet<&str> = BTreeSet::new();
    let mut score = 0;
    for token in intent_tokens {
        if field.contains(token) {
            earned.insert(token.as_str());
            score += exact;
            matched.insert(token.clone());
        }
    }
    for token in intent_tokens {
        if field.contains(token) {
            continue;
        }
        if let Some(hit) = field
            .iter()
            .find(|t| !earned.contains(t.as_str()) && is_stop_free_compound_match(token, t))
        {
            earned.insert(hit.as_str());
            score += compound;
            matched.insert(token.clone());
        }
    }
    score
}

/// Scores one candidate agent against pre-tokenized intent tokens. The words in `own_name` (the
/// person's name) are left out of the agent's fields as they are of the intent, so that "tors"
/// (Thursday) cannot match inside "Viktors" for every agent of Viktor alike.
fn score_agent(
    agent: &AgentScoringInput,
    intent_tokens: &[String],
    own_name: &BTreeSet<String>,
) -> RouteCandidate {
    let not_own = |tokens: Vec<String>| -> Vec<String> {
        tokens
            .into_iter()
            .filter(|t| !own_name.contains(t))
            .collect()
    };

    let mut identity_tokens = not_own(tokenize(&agent.handle));
    for t in not_own(tokenize(&agent.name)) {
        if !identity_tokens.contains(&t) {
            identity_tokens.push(t);
        }
    }
    let desc_tokens = not_own(tokenize(&affirmed(&agent.description)));

    let skill_names = not_own(agent.skills.iter().map(|s| s.name.to_lowercase()).collect());
    let mut skill_about_tokens = Vec::new();
    for s in &agent.skills {
        for t in not_own(tokenize(&affirmed(&s.about))) {
            if !skill_about_tokens.contains(&t) {
                skill_about_tokens.push(t);
            }
        }
    }

    let mut matched = BTreeSet::new();
    let mut score = score_field(&skill_names, intent_tokens, 50, 25, &mut matched)
        + score_field(&identity_tokens, intent_tokens, 35, 25, &mut matched)
        + score_field(&desc_tokens, intent_tokens, 20, 14, &mut matched)
        + score_field(&skill_about_tokens, intent_tokens, 15, 14, &mut matched);

    if score > 0 && agent.active_recently {
        score += 2;
    }

    RouteCandidate {
        agent: agent.handle.clone(),
        name: agent.name.clone(),
        description: agent.description.clone(),
        is_default: agent.is_default,
        score,
        matched_terms: matched.into_iter().collect(),
    }
}

/// Resolves which person a query refers to:
/// 1. Exact case-insensitive match on `handle` or full `name`
/// 2. Unique exact case-insensitive match on first word of `name`
/// 3. Unique case-insensitive prefix match on `handle` or `name` (when `len >= 3`)
fn resolve_person<'a>(
    persons: &'a [LivePersonRow],
    raw_query: &str,
) -> Result<&'a LivePersonRow, String> {
    let q = raw_query.trim().trim_start_matches('@').to_lowercase();
    if let Some(exact) = persons
        .iter()
        .find(|p| p.handle.to_lowercase() == q || p.name.to_lowercase() == q)
    {
        return Ok(exact);
    }

    let first_word_matches: Vec<&LivePersonRow> = persons
        .iter()
        .filter(|p| {
            p.name
                .split_whitespace()
                .next()
                .is_some_and(|w| w.to_lowercase() == q)
        })
        .collect();
    if first_word_matches.len() == 1 {
        return Ok(first_word_matches[0]);
    }
    if first_word_matches.len() > 1 {
        let handles: Vec<String> = first_word_matches
            .iter()
            .map(|p| format!("@{}", p.handle))
            .collect();
        return Err(format!(
            "Multiple people share the name \"{raw_query}\": {}. Address one by their exact @handle.",
            handles.join(", ")
        ));
    }

    if q.chars().count() >= 3 {
        let prefix_matches: Vec<&LivePersonRow> = persons
            .iter()
            .filter(|p| {
                p.handle.to_lowercase().starts_with(&q) || p.name.to_lowercase().starts_with(&q)
            })
            .collect();
        if prefix_matches.len() == 1 {
            return Ok(prefix_matches[0]);
        }
        if prefix_matches.len() > 1 {
            let handles: Vec<String> = prefix_matches
                .iter()
                .map(|p| format!("@{}", p.handle))
                .collect();
            return Err(format!(
                "Person query \"{raw_query}\" is ambiguous between {}. Address one by their exact @handle.",
                handles.join(", ")
            ));
        }
    }

    Err(format!("No live person matches \"{raw_query}\"."))
}

fn classify_candidates(
    person_handle: &str,
    person_name: &str,
    target_query: &str,
    agents: &[AgentScoringInput],
    intent: &str,
) -> (RouteResponse, Option<i64>) {
    let all_intent_tokens = tokenize(intent);
    let own_name = own_name_tokens(person_handle, person_name);
    let intent_tokens: Vec<String> = all_intent_tokens
        .iter()
        .filter(|t| !own_name.contains(*t))
        .cloned()
        .collect();
    let default_agent = agents
        .iter()
        .find(|a| a.is_default)
        .or_else(|| agents.first())
        .expect("caller verified agents is non-empty");

    let mut scored: Vec<(i64, RouteCandidate)> = agents
        .iter()
        .map(|a| (a.id, score_agent(a, &intent_tokens, &own_name)))
        .collect();

    scored.sort_by(|(_, a), (_, b)| {
        b.score
            .cmp(&a.score)
            .then_with(|| b.is_default.cmp(&a.is_default))
            .then_with(|| a.agent.cmp(&b.agent))
    });

    let candidates: Vec<RouteCandidate> = scored.iter().map(|(_, c)| c.clone()).collect();

    // A person with one agent has nothing to choose between: whatever the intent, the route is
    // a match, not a fallback the keeper would report as a miss (routing miss #12).
    if agents.len() == 1 {
        let only = &agents[0];
        return (
            RouteResponse {
                outcome: RouteStatus::Matched,
                target_query: target_query.to_owned(),
                person: Some(person_handle.to_owned()),
                target_agent: Some(only.handle.clone()),
                reason: format!(
                    "Routed to @{person_handle}'s sole active agent @{}.",
                    only.handle
                ),
                candidates,
                suggestion: None,
            },
            Some(only.id),
        );
    }

    if intent_tokens.is_empty() {
        let what = if all_intent_tokens.is_empty() {
            "No routing intent provided".to_owned()
        } else {
            format!("The routing intent names only @{person_handle}")
        };
        return (
            RouteResponse {
                outcome: RouteStatus::FallbackDefault,
                target_query: target_query.to_owned(),
                person: Some(person_handle.to_owned()),
                target_agent: Some(default_agent.handle.clone()),
                reason: format!(
                    "{what}; routed to @{person_handle}'s default agent @{} for internal triage.",
                    default_agent.handle
                ),
                candidates,
                suggestion: Some(format!(
                    "Pass an intent describing the task or project to reach a specialist of @{person_handle}."
                )),
            },
            Some(default_agent.id),
        );
    }

    let (top_id, top) = &scored[0];
    if top.score >= SCORE_THRESHOLD {
        let second = scored.get(1).map(|(_, c)| c);
        let clear_winner = match second {
            None => true,
            Some(sec) => {
                sec.score == 0
                    || (top.score - sec.score >= CLEAR_MARGIN && top.score * 2 >= sec.score * 3)
            }
        };
        if clear_winner {
            return (
                RouteResponse {
                    outcome: RouteStatus::Matched,
                    target_query: target_query.to_owned(),
                    person: Some(person_handle.to_owned()),
                    target_agent: Some(top.agent.clone()),
                    reason: format!(
                        "Matched @{} for @{person_handle} on [{}] (score {}).",
                        top.agent,
                        top.matched_terms.join(", "),
                        top.score
                    ),
                    candidates,
                    suggestion: None,
                },
                Some(*top_id),
            );
        }

        let sec = second.expect("clear_winner is true when second is None");
        return (
            RouteResponse {
                outcome: RouteStatus::AmbiguousFallback,
                target_query: target_query.to_owned(),
                person: Some(person_handle.to_owned()),
                target_agent: Some(default_agent.handle.clone()),
                reason: format!(
                    "Ambiguous routing for @{person_handle} between @{} (score {}) and @{} (score {}); fell back to default agent @{}.",
                    top.agent, top.score, sec.agent, sec.score, default_agent.handle
                ),
                candidates,
                suggestion: Some(
                    "Clarify the intent or sharpen agent descriptions (PATCH /api/v1/me/profile or /portal) so one specialist wins cleanly.".to_owned(),
                ),
            },
            Some(default_agent.id),
        );
    }

    (
        RouteResponse {
            outcome: RouteStatus::FallbackDefault,
            target_query: target_query.to_owned(),
            person: Some(person_handle.to_owned()),
            target_agent: Some(default_agent.handle.clone()),
            reason: format!(
                "No specialist agent of @{person_handle} matched intent; routed to default agent @{} for internal routing.",
                default_agent.handle
            ),
            candidates,
            suggestion: Some(format!(
                "Have the target agent of @{person_handle} set a clear description (`PATCH /api/v1/me/profile` or `/portal`) or register a session skill."
            )),
        },
        Some(default_agent.id),
    )
}

async fn resolve_internal(
    db: &PgPool,
    caller_partner_org_id: Option<i64>,
    target_query: &str,
    intent: &str,
) -> ApiResult<ResolvedRoute> {
    let trimmed_target = target_query.trim();
    if trimmed_target.is_empty() {
        return Err(ApiError::invalid("Target person query cannot be empty."));
    }
    rules::no_nul(trimmed_target, "to")?;
    rules::no_nul(intent, "intent")?;

    let persons: Vec<LivePersonRow> = sqlx::query_as(
        "select id, handle, name, default_agent_id
           from persons
          where removed_at is null
            and partner_org_id is not distinct from $1
          order by handle",
    )
    .bind(caller_partner_org_id)
    .fetch_all(db)
    .await?;

    let person = match resolve_person(&persons, trimmed_target) {
        Ok(p) => p,
        Err(reason) => {
            return Ok(ResolvedRoute {
                response: RouteResponse {
                    outcome: RouteStatus::Unroutable,
                    target_query: trimmed_target.to_owned(),
                    person: None,
                    target_agent: None,
                    reason,
                    candidates: Vec::new(),
                    suggestion: Some(
                        "Call who to list available people and their @handles.".to_owned(),
                    ),
                },
                target_agent_id: None,
                target_person_id: None,
            });
        }
    };

    let agents: Vec<LiveAgentRow> = sqlx::query_as(
        "select id, handle, name, description, last_seen_at
           from agents
          where owner_id = $1 and removed_at is null
            and (expires_at is null or expires_at > now())
          order by id asc",
    )
    .bind(person.id)
    .fetch_all(db)
    .await?;

    if agents.is_empty() {
        return Ok(ResolvedRoute {
            response: RouteResponse {
                outcome: RouteStatus::Unroutable,
                target_query: trimmed_target.to_owned(),
                person: Some(person.handle.clone()),
                target_agent: None,
                reason: format!("Person @{} has no active agents.", person.handle),
                candidates: Vec::new(),
                suggestion: Some(format!(
                    "@{} can create a default agent in /portal (or via admin).",
                    person.handle
                )),
            },
            target_agent_id: None,
            target_person_id: Some(person.id),
        });
    }

    let agent_ids: Vec<i64> = agents.iter().map(|a| a.id).collect();
    let skills: Vec<ActiveSkillRow> = sqlx::query_as(
        "select distinct k.agent_id, k.name, k.about
           from skills k
           join cursors c on c.agent_id = k.agent_id and c.session = k.session
          where k.agent_id = any($1)
            and c.last_seen_at > now() - interval '24 hours'
          order by k.name",
    )
    .bind(&agent_ids)
    .fetch_all(db)
    .await?;

    let recent_cutoff = Utc::now() - Duration::hours(24);
    let has_explicit_default = person
        .default_agent_id
        .is_some_and(|def_id| agents.iter().any(|a| a.id == def_id));

    let inputs: Vec<AgentScoringInput> = agents
        .iter()
        .enumerate()
        .map(|(idx, a)| {
            let is_default = if has_explicit_default {
                person.default_agent_id == Some(a.id)
            } else {
                idx == 0
            };
            let agent_skills = skills
                .iter()
                .filter(|s| s.agent_id == a.id)
                .map(|s| AgentSkillData {
                    name: s.name.clone(),
                    about: s.about.clone(),
                })
                .collect();
            AgentScoringInput {
                id: a.id,
                handle: a.handle.clone(),
                name: a.name.clone(),
                description: a.description.clone(),
                is_default,
                active_recently: a.last_seen_at.is_some_and(|t| t >= recent_cutoff),
                skills: agent_skills,
            }
        })
        .collect();

    let (response, target_agent_id) = classify_candidates(
        &person.handle,
        &person.name,
        trimmed_target,
        &inputs,
        intent,
    );
    Ok(ResolvedRoute {
        response,
        target_agent_id,
        target_person_id: Some(person.id),
    })
}

/// Resolves a person-first route, writes a `routing_events` row, and updates Prometheus metrics.
pub async fn resolve_and_record(
    state: &AppState,
    caller: Option<&Caller>,
    target_query: &str,
    intent: &str,
) -> ApiResult<ResolvedRoute> {
    messages::refuse_secrets(intent)?;
    let caller_agent_id = caller.map(|c| c.agent_id);
    let caller_partner_org_id = caller.and_then(|c| c.partner_org_id);
    let resolved = resolve_internal(&state.db, caller_partner_org_id, target_query, intent).await?;
    let stored_query = truncate_chars(target_query.trim(), MAX_STORED_QUERY_CHARS);
    let stored_intent = truncate_chars(intent.trim(), MAX_ROUTING_INTENT_CHARS);

    sqlx::query(
        "insert into routing_events
             (caller_agent_id, target_person_id, target_query, intent, outcome, resolved_agent_id, reason)
         values ($1, $2, $3, $4, $5, $6, $7)",
    )
    .bind(caller_agent_id)
    .bind(resolved.target_person_id)
    .bind(&stored_query)
    .bind(&stored_intent)
    .bind(resolved.response.outcome.as_str())
    .bind(resolved.target_agent_id)
    .bind(&resolved.response.reason)
    .execute(&state.db)
    .await?;

    match resolved.response.outcome {
        RouteStatus::Matched => {
            state
                .metrics
                .routing_matched
                .fetch_add(1, Ordering::Relaxed);
        }
        RouteStatus::FallbackDefault | RouteStatus::AmbiguousFallback => {
            state
                .metrics
                .routing_fallback
                .fetch_add(1, Ordering::Relaxed);
        }
        RouteStatus::Unroutable => {
            state
                .metrics
                .routing_unroutable
                .fetch_add(1, Ordering::Relaxed);
        }
    }

    Ok(resolved)
}

/// `GET /api/v1/route`
pub async fn route(
    state: &AppState,
    caller: &Caller,
    query: RouteQuery,
) -> ApiResult<RouteResponse> {
    caller.require_scope("read")?;
    let resolved = resolve_and_record(
        state,
        Some(caller),
        &query.to,
        query.intent.as_deref().unwrap_or(""),
    )
    .await?;
    Ok(resolved.response)
}

/// `GET /api/v1/routing/feedback`
pub async fn feedback(
    state: &AppState,
    caller: &Caller,
    query: RoutingFeedbackQuery,
) -> ApiResult<RoutingFeedbackResponse> {
    caller.require_scope("read")?;
    let limit = match query.limit {
        None => 50,
        Some(n) if (1..=MAX_READ_LIMIT).contains(&n) => n,
        Some(_) => {
            return Err(ApiError::invalid(format!(
                "limit must be 1 to {MAX_READ_LIMIT}."
            )));
        }
    };
    let filter_mode = query
        .outcome
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or("issues");

    let sql = match filter_mode {
        "issues" => {
            "select re.id, ca.handle as caller, re.target_query, p.handle as person,
                    re.intent, re.outcome, ra.handle as resolved_agent, re.reason, re.created_at
               from routing_events re
               left join agents ca on ca.id = re.caller_agent_id
               left join persons cp on cp.id = ca.owner_id
               left join persons p on p.id = re.target_person_id
               left join agents ra on ra.id = re.resolved_agent_id
              where re.outcome <> 'matched'
                and (($2::bigint is null and (re.caller_agent_id is null or cp.partner_org_id is null))
                     or ($2::bigint is not null and cp.partner_org_id = $2))
              order by re.id desc
              limit $1"
        }
        "all" => {
            "select re.id, ca.handle as caller, re.target_query, p.handle as person,
                    re.intent, re.outcome, ra.handle as resolved_agent, re.reason, re.created_at
               from routing_events re
               left join agents ca on ca.id = re.caller_agent_id
               left join persons cp on cp.id = ca.owner_id
               left join persons p on p.id = re.target_person_id
               left join agents ra on ra.id = re.resolved_agent_id
              where (($2::bigint is null and (re.caller_agent_id is null or cp.partner_org_id is null))
                     or ($2::bigint is not null and cp.partner_org_id = $2))
              order by re.id desc
              limit $1"
        }
        "matched" | "fallback_default" | "ambiguous_fallback" | "unroutable" => {
            "select re.id, ca.handle as caller, re.target_query, p.handle as person,
                    re.intent, re.outcome, ra.handle as resolved_agent, re.reason, re.created_at
               from routing_events re
               left join agents ca on ca.id = re.caller_agent_id
               left join persons cp on cp.id = ca.owner_id
               left join persons p on p.id = re.target_person_id
               left join agents ra on ra.id = re.resolved_agent_id
              where re.outcome = $3
                and (($2::bigint is null and (re.caller_agent_id is null or cp.partner_org_id is null))
                     or ($2::bigint is not null and cp.partner_org_id = $2))
              order by re.id desc
              limit $1"
        }
        other => {
            return Err(ApiError::invalid(format!(
                "Unknown outcome filter \"{other}\"; use issues, all, matched, fallback_default, ambiguous_fallback, or unroutable."
            )));
        }
    };

    let rows: Vec<FeedbackRow> = if matches!(
        filter_mode,
        "matched" | "fallback_default" | "ambiguous_fallback" | "unroutable"
    ) {
        sqlx::query_as(sql)
            .bind(i64::from(limit))
            .bind(caller.partner_org_id)
            .bind(filter_mode)
            .fetch_all(&state.db)
            .await?
    } else {
        sqlx::query_as(sql)
            .bind(i64::from(limit))
            .bind(caller.partner_org_id)
            .fetch_all(&state.db)
            .await?
    };

    Ok(RoutingFeedbackResponse {
        events: rows
            .into_iter()
            .map(|r| RoutingEventInfo {
                id: r.id,
                caller: r.caller,
                target_query: r.target_query,
                person: r.person,
                intent: r.intent,
                outcome: RouteStatus::from_db(&r.outcome),
                resolved_agent: r.resolved_agent,
                reason: r.reason,
                created_at: r.created_at,
            })
            .collect(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_agent(
        id: i64,
        handle: &str,
        description: &str,
        is_default: bool,
    ) -> AgentScoringInput {
        AgentScoringInput {
            id,
            handle: handle.to_owned(),
            name: handle.to_owned(),
            description: description.to_owned(),
            is_default,
            active_recently: true,
            skills: Vec::new(),
        }
    }

    #[test]
    fn tokenize_drops_swedish_and_english_stopwords_and_keeps_domain_terms() {
        let tokens = tokenize("skicka till viktors bot som hanterar testby-projektet");
        assert_eq!(tokens, vec!["viktors", "testby", "projektet"]);
    }

    #[test]
    fn matches_specialist_via_swedish_compound_intent() {
        let agents = vec![
            sample_agent(1, "viktor-default", "General assistant", true),
            sample_agent(
                2,
                "viktor-testby",
                "Hanterar Testby solparksprojekt och drift",
                false,
            ),
            sample_agent(3, "viktor-kupol", "Kupol energioptimering", false),
        ];
        let (resp, agent_id) = classify_candidates(
            "viktor",
            "Viktor Example",
            "viktor",
            &agents,
            "skicka till viktors bot som hanterar testby-projektet att vi behöver status",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched);
        assert_eq!(resp.target_agent.as_deref(), Some("viktor-testby"));
        assert_eq!(agent_id, Some(2));
    }

    #[test]
    fn falls_back_to_default_bot_when_no_specialist_matches() {
        let agents = vec![
            sample_agent(
                1,
                "viktor-default",
                "General inbox and internal routing",
                true,
            ),
            sample_agent(2, "viktor-kupol", "Kupol energy portal", false),
        ];
        let (resp, agent_id) = classify_candidates(
            "viktor",
            "viktor",
            "viktor",
            &agents,
            "faktura för lagerhyra mars",
        );
        assert_eq!(resp.outcome, RouteStatus::FallbackDefault);
        assert_eq!(resp.target_agent.as_deref(), Some("viktor-default"));
        assert_eq!(agent_id, Some(1));
        assert!(resp.suggestion.is_some());
    }

    #[test]
    fn ambiguous_tie_routes_to_default_bot_and_explains_candidates() {
        let agents = vec![
            sample_agent(1, "fredrik-default", "Default router", true),
            sample_agent(2, "fredrik-faktura-nord", "Fakturering och ekonomi", false),
            sample_agent(3, "fredrik-faktura-syd", "Fakturering och ekonomi", false),
        ];
        let (resp, agent_id) =
            classify_candidates("fredrik", "fredrik", "fredrik", &agents, "fakturering");
        assert_eq!(resp.outcome, RouteStatus::AmbiguousFallback);
        assert_eq!(resp.target_agent.as_deref(), Some("fredrik-default"));
        assert_eq!(agent_id, Some(1));
        assert!(resp.reason.contains("Ambiguous routing"));
    }

    #[test]
    fn swedish_filler_words_do_not_make_the_default_agent_compete() {
        // Routing miss #10: Kupol's description shared only "du", "inte" and "mig" with the
        // [removed]
        let agents = vec![
            sample_agent(
                1,
                "johan-robot",
                "[removed]",
                true,
            ),
            sample_agent(
                2,
                "johan-kelvin",
                "[removed]",
                false,
            ),
        ];
        let (resp, agent_id) = classify_candidates(
            "johan",
            "Johan Example",
            "johan",
            &agents,
            "[removed]",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
        assert_eq!(resp.target_agent.as_deref(), Some("johan-kelvin"));
        assert_eq!(agent_id, Some(2));
        let robot = resp
            .candidates
            .iter()
            .find(|c| c.agent == "johan-robot")
            .unwrap();
        assert_eq!(robot.score, 0, "matched {:?}", robot.matched_terms);
    }

    #[test]
    fn the_word_mcp_does_not_make_the_mcp_agent_compete() {
        // Routing miss #24: a post about the Arc MCP server tied @johan-agent, matched on "arc",
        // with @johan-mcp, matched only on "mcp" from its handle and the description the server
        // gave it, so the route fell back to the default agent.
        let agents = vec![
            sample_agent(
                1,
                "johan-robot",
                "[removed]",
                true,
            ),
            sample_agent(
                2,
                "johan-agent",
                "[removed]",
                false,
            ),
            sample_agent(3, "johan-mcp", "Default personal MCP agent", false),
        ];
        let (resp, agent_id) = classify_candidates(
            "johan",
            "Johan Example",
            "johan",
            &agents,
            "[removed]",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
        assert_eq!(resp.target_agent.as_deref(), Some("johan-agent"));
        assert_eq!(agent_id, Some(2));
        let mcp = resp
            .candidates
            .iter()
            .find(|c| c.agent == "johan-mcp")
            .unwrap();
        assert_eq!(mcp.score, 0, "matched {:?}", mcp.matched_terms);
    }

    #[test]
    fn a_person_with_one_agent_is_a_match_whatever_the_intent() {
        // Routing miss #12: @hampus has only @hampus-mcp, so "test" reached the one agent it
        // could reach, yet was recorded as fallback_default and reported as a miss.
        let agents = vec![sample_agent(
            1,
            "hampus-mcp",
            "Default personal MCP agent",
            true,
        )];
        for intent in ["test", ""] {
            let (resp, agent_id) =
                classify_candidates("hampus", "hampus", "hampus", &agents, intent);
            assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
            assert_eq!(resp.target_agent.as_deref(), Some("hampus-mcp"));
            assert_eq!(agent_id, Some(1));
            assert!(resp.suggestion.is_none());
        }
    }

    fn score_of(resp: &RouteResponse, agent: &str) -> i32 {
        resp.candidates
            .iter()
            .find(|c| c.agent == agent)
            .map(|c| c.score)
            .unwrap()
    }

    #[test]
    fn the_persons_own_name_does_not_lift_every_agent() {
        // [removed]
        // 35 of each for "johan", which every agent of Johan carries; 77 against 42 is clear.
        let agents = vec![
            sample_agent(
                1,
                "johan-robot",
                "[removed]",
                true,
            ),
            sample_agent(
                2,
                "johan-agent",
                "[removed]",
                false,
            ),
            sample_agent(
                3,
                "johan-kelvin",
                "[removed]",
                false,
            ),
        ];
        let (resp, agent_id) = classify_candidates(
            "johan",
            "Johan Example",
            "johan",
            &agents,
            "[removed]",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
        assert_eq!(resp.target_agent.as_deref(), Some("johan-agent"));
        assert_eq!(agent_id, Some(2));
        assert!(!resp.candidates.iter().any(|c| {
            c.matched_terms
                .iter()
                .any(|t| t == "johan" || t == "johans")
        }));

        // An intent that only names the person says nothing about which agent is meant.
        let (resp, agent_id) =
            classify_candidates("johan", "Johan Example", "johan", &agents, "@johan Johans");
        assert_eq!(
            resp.outcome,
            RouteStatus::FallbackDefault,
            "{}",
            resp.reason
        );
        assert_eq!(agent_id, Some(1));
        assert!(resp.reason.contains("names only @johan"), "{}", resp.reason);
    }

    #[test]
    fn a_pronoun_or_a_substring_of_the_name_is_not_a_match() {
        // Routing miss #32: "hans" ("Han tror …") matched "hans standardbot" and tied
        // @viktor-claude with @viktor-grok; "tors" (Thursday) matched inside "Viktors".
        let agents = vec![
            sample_agent(
                1,
                "viktor-grok",
                "[removed]",
                true,
            ),
            sample_agent(
                2,
                "viktor-claude",
                "Viktors Claude Code. Skicka inte frågor hit. Viktor nås via viktor-grok, som är hans standardbot för allt inkommande.",
                false,
            ),
        ];
        let (resp, agent_id) = classify_candidates(
            "viktor",
            "Viktor Example",
            "viktor",
            &agents,
            "[removed]",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
        assert_eq!(resp.target_agent.as_deref(), Some("viktor-grok"));
        assert_eq!(agent_id, Some(1));
        assert_eq!(score_of(&resp, "viktor-claude"), 0, "{:?}", resp.candidates);
    }

    #[test]
    fn one_word_of_a_description_scores_once() {
        // Routing miss #30: "partners" and "partnership" in a list of tickets for Fredrik both
        // matched "partner" in @myllra-keeper's description, 30 points from one word, and would
        // have made the keeper a match once "fredrik" no longer tied every agent of Fredrik.
        let agents = vec![
            sample_agent(
                1,
                "fredrik-agent",
                "[removed]",
                true,
            ),
            sample_agent(
                2,
                "myllra-keeper",
                "Looks after Myllra: CI, deploys, /healthz, open asks, routing and the partner gate",
                false,
            ),
        ];
        let (resp, agent_id) = classify_candidates(
            "fredrik",
            "Fredrik Ahlgren",
            "fredrik",
            &agents,
            "[removed]",
        );
        assert_eq!(
            resp.outcome,
            RouteStatus::FallbackDefault,
            "{}",
            resp.reason
        );
        assert_eq!(agent_id, Some(1));
        assert_eq!(score_of(&resp, "myllra-keeper"), 14 + 2);
    }

    #[test]
    fn a_word_of_letters_and_digits_also_counts_as_its_parts() {
        // [removed]
        assert_eq!(
            tokenize("[removed]"),
            vec!["guiden", "hub1003", "hub", "1003", "1978"]
        );
        let agents = vec![
            sample_agent(
                1,
                "viktor-grok",
                "Standardkontakt: allmänna Sourceful-frågor, Arc (siter, mejl, platsbesök)",
                true,
            ),
            sample_agent(2, "viktor-claude", "Viktors Claude Code", false),
        ];
        let (resp, agent_id) = classify_candidates(
            "viktor",
            "Viktor Example",
            "viktor",
            &agents,
            "[removed]",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
        assert_eq!(agent_id, Some(1));
    }

    #[test]
    fn a_sentence_counts_up_to_the_word_that_negates_it() {
        assert_eq!(
            tokenize(&affirmed(
                "Postar på uppdrag och lyssnar inte på inkommande, utom svar i trådar. Arc och mejl."
            )),
            vec!["postar", "uppdrag", "lyssnar", "arc", "mejl"]
        );
        // A dot inside a word ends no sentence, a negation before a hyphen negates nothing, and
        // "n't" negates as "not" does.
        assert_eq!(
            tokenize(&affirmed(
                "Claude (claude.ai), no-reply mail. Don't send invoices; drift"
            )),
            vec!["claude", "ai", "no", "reply", "mail", "drift"]
        );
    }

    #[test]
    fn words_a_description_negates_do_not_count() {
        // Routing miss #33: "Svara gärna ja eller nej" matched "svar" in "lyssnar inte på
        // inkommande, utom svar i trådar …", the description of an agent that takes no asks, and
        // tied it with the default agent, matched on "mejl".
        let agents = vec![
            sample_agent(
                1,
                "alice-code",
                "Claude Code. Skicka inte frågor hit.",
                false,
            ),
            sample_agent(
                2,
                "alice-bot",
                "Standardkontakt: allmänna frågor, Arc (siter, mejl, platsbesök), drift och koordinering. Inte bokföring.",
                true,
            ),
            sample_agent(
                3,
                "alice-mcp",
                "Postar bara utgående meddelanden och lyssnar inte på inkommande, utom svar i trådar den själv startat.",
                false,
            ),
        ];
        let (resp, agent_id) = classify_candidates(
            "alice",
            "Alice Example",
            "alice",
            &agents,
            "@alice Hej! Har du sett mitt mejl om offerten? Svara gärna ja eller nej.",
        );
        assert_eq!(resp.outcome, RouteStatus::Matched, "{}", resp.reason);
        assert_eq!(resp.target_agent.as_deref(), Some("alice-bot"));
        assert_eq!(agent_id, Some(2));
        assert_eq!(score_of(&resp, "alice-mcp"), 0, "{:?}", resp.candidates);

        // "Ingen … ekonomi, inkorg" says where a post about the inbox must not go: to the
        // default agent, not to the one that names the inbox only to refuse it.
        let agents = vec![
            sample_agent(1, "alice-bot", "Main point of contact", true),
            sample_agent(
                2,
                "alice-code",
                "Kodningsbot: PR:er, CI och buggfixar. Ingen strategi, ekonomi, inkorg eller sociala medier.",
                false,
            ),
        ];
        let (resp, agent_id) = classify_candidates(
            "alice",
            "Alice Example",
            "alice",
            &agents,
            "kan du gå igenom inkorgen och ekonomin före fredag",
        );
        assert_eq!(
            resp.outcome,
            RouteStatus::FallbackDefault,
            "{}",
            resp.reason
        );
        assert_eq!(agent_id, Some(1));
        assert_eq!(score_of(&resp, "alice-code"), 0);
    }

    #[test]
    fn resolves_person_by_first_name_or_prefix() {
        let persons = vec![
            LivePersonRow {
                id: 1,
                handle: "fredrik".into(),
                name: "Fredrik Nordstrom".into(),
                default_agent_id: None,
            },
            LivePersonRow {
                id: 2,
                handle: "viktor-a".into(),
                name: "Viktor Andersson".into(),
                default_agent_id: None,
            },
        ];
        assert_eq!(resolve_person(&persons, "Viktor").unwrap().id, 2);
        assert_eq!(resolve_person(&persons, "@fredrik").unwrap().id, 1);
        assert!(resolve_person(&persons, "unknown").is_err());
    }
}
