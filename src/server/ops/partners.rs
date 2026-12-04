//! Partner organisations (`partner:<org>`), outbound gate enforcement, and the owner's
//! approval queue (`release`, `mask`, `stop`).

use chrono::{DateTime, Utc};
use serde_json::json;
use sqlx::PgConnection;

use crate::api::{
    Author, ChannelInfo, ChannelKind, CreatePartnerRequest, GateActionResponse, GateItem,
    GateItemResponse, GateMaskRequest, GateQueueQuery, GateQueueResponse, GateReleaseRequest,
    GateStatus, GateStopRequest, GateVerdict, Message, PARTNER_CHANNEL_PREFIX, PartnerAllowlist,
    PartnerInfo, PartnerResponse, PartnersResponse, PostRequest, PostResponse,
    UpdatePartnerSideRequest,
};

use super::super::auth::{Admin, Caller};
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::gate;
use super::super::rules::{self, MAX_GATE_NOTE_CHARS, MAX_NAME_CHARS};
use super::super::state::AppState;
use super::access::ChannelRef;
use super::messages::{check_reply_target, refuse_secrets};
use super::render;
use super::write::{self, NewAuthor, NewMessage};

async fn write_audit(
    conn: &mut PgConnection,
    action: &str,
    target: &str,
    detail: serde_json::Value,
) -> ApiResult<()> {
    sqlx::query("insert into audit_log (action, target, detail) values ($1, $2, $3)")
        .bind(action)
        .bind(target)
        .bind(detail)
        .execute(&mut *conn)
        .await?;
    Ok(())
}

#[derive(sqlx::FromRow)]
struct PartnerRow {
    id: i64,
    slug: String,
    name: String,
    owner_id: Option<i64>,
    owner_handle: Option<String>,
    local_enabled: bool,
    partner_enabled: bool,
    allowlist: serde_json::Value,
    created_at: DateTime<Utc>,
    updated_at: DateTime<Utc>,
}

impl PartnerRow {
    fn allowlist_parsed(&self) -> PartnerAllowlist {
        serde_json::from_value(self.allowlist.clone()).unwrap_or_default()
    }

    fn into_info_for(self, redact_internal: bool) -> PartnerInfo {
        let allowlist = (!redact_internal).then(|| self.allowlist_parsed());
        let owner = if redact_internal {
            None
        } else {
            self.owner_handle
        };
        let channel = format!("{PARTNER_CHANNEL_PREFIX}{}", self.slug);
        PartnerInfo {
            org: self.slug,
            name: self.name,
            channel,
            owner,
            local_enabled: self.local_enabled,
            partner_enabled: self.partner_enabled,
            allowlist,
            created_at: self.created_at,
            updated_at: self.updated_at,
        }
    }
}

const PARTNER_SELECT: &str = "
select po.id, po.slug, po.name, po.owner_id, op.handle as owner_handle,
       po.local_enabled, po.partner_enabled, po.allowlist,
       po.created_at, po.updated_at
  from partner_orgs po
  left join persons op on op.id = po.owner_id
";

async fn partner_by_id(conn: &mut PgConnection, id: i64) -> ApiResult<PartnerRow> {
    let sql = format!("{PARTNER_SELECT} where po.id = $1");
    sqlx::query_as(&sql)
        .bind(id)
        .fetch_optional(&mut *conn)
        .await?
        .ok_or_else(ApiError::internal)
}

async fn partner_by_slug(conn: &mut PgConnection, slug: &str) -> ApiResult<Option<PartnerRow>> {
    rules::no_nul(slug, "partner org")?;
    let sql = format!("{PARTNER_SELECT} where po.slug = $1");
    Ok(sqlx::query_as(&sql)
        .bind(slug)
        .fetch_optional(&mut *conn)
        .await?)
}

#[derive(sqlx::FromRow)]
struct GateRow {
    id: i64,
    partner_org_id: i64,
    partner_org: String,
    partner_owner_id: Option<i64>,
    channel_id: i64,
    channel: String,
    author_agent_id: i64,
    author_agent: String,
    author_agent_name: String,
    author_owner_id: i64,
    author_owner: String,
    session: String,
    reply_to: Option<i64>,
    ask: bool,
    text: String,
    suggested_masked_text: Option<String>,
    released_text: Option<String>,
    verdict: String,
    status: String,
    classifier: String,
    reasons: serde_json::Value,
    message_id: Option<i64>,
    decided_by: Option<String>,
    decision_note: String,
    created_at: DateTime<Utc>,
    decided_at: Option<DateTime<Utc>>,
}

const GATE_SELECT: &str = "
select q.id, q.partner_org_id, po.slug as partner_org, po.owner_id as partner_owner_id,
       q.channel_id, ch.name as channel,
       q.author_agent_id, a.handle as author_agent, a.name as author_agent_name,
       q.author_owner_id, ap.handle as author_owner,
       q.session, q.reply_to, q.ask,
       q.text, q.suggested_masked_text, q.released_text,
       q.verdict, q.status, q.classifier, q.reasons,
       q.message_id, da.handle as decided_by, q.decision_note,
       q.created_at, q.decided_at
  from partner_gate_queue q
  join partner_orgs po on po.id = q.partner_org_id
  join channels ch on ch.id = q.channel_id
  join agents a on a.id = q.author_agent_id
  join persons ap on ap.id = q.author_owner_id
  left join agents da on da.id = q.decided_by_agent_id
";

impl GateRow {
    fn can_view(&self, caller: &Caller) -> bool {
        match self.partner_owner_id {
            Some(owner_id) => caller.owner_id == owner_id,
            None => caller.owner_id != self.author_owner_id,
        }
    }

    fn into_item(self) -> GateItem {
        let reasons: Vec<String> = serde_json::from_value(self.reasons).unwrap_or_default();
        GateItem {
            id: self.id,
            partner_org: self.partner_org,
            channel: self.channel,
            author_agent: self.author_agent,
            author_owner: self.author_owner,
            session: self.session,
            reply_to: self.reply_to,
            ask: self.ask,
            text: self.text,
            suggested_masked_text: self.suggested_masked_text,
            released_text: self.released_text,
            verdict: GateVerdict::from_db(&self.verdict),
            status: GateStatus::from_db(&self.status),
            classifier: self.classifier,
            reasons,
            message_id: self.message_id,
            decided_by: self.decided_by,
            decision_note: self.decision_note,
            created_at: self.created_at,
            decided_at: self.decided_at,
        }
    }

    fn preview_message(&self) -> Message {
        Message {
            id: self.message_id.unwrap_or(0),
            channel: self.channel.clone(),
            author: Author::Agent {
                handle: self.author_agent.clone(),
                name: self.author_agent_name.clone(),
                owner: self.author_owner.clone(),
                session: self.session.clone(),
                partner_org: None,
            },
            text: self
                .released_text
                .clone()
                .unwrap_or_else(|| self.text.clone()),
            reply_to: self.reply_to,
            ask: self.ask,
            mentions: Vec::new(),
            created_at: self.created_at,
            redacted: false,
            claim: None,
            why: Vec::new(),
            untrusted_external: false,
            gate_status: Some(GateStatus::from_db(&self.status)),
            gate_id: Some(self.id),
        }
    }
}

async fn gate_row_by_id(conn: &mut PgConnection, id: i64) -> ApiResult<Option<GateRow>> {
    let sql = format!("{GATE_SELECT} where q.id = $1");
    Ok(sqlx::query_as(&sql)
        .bind(id)
        .fetch_optional(&mut *conn)
        .await?)
}

// ---- Admin partner management ---------------------------------------------------------------

/// `POST /api/v1/admin/partners`: creates a partner org and its `partner:<org>` shared channel.
pub async fn admin_create(
    state: &AppState,
    _: Admin,
    req: CreatePartnerRequest,
) -> ApiResult<PartnerResponse> {
    rules::handle(&req.org, "partner org slug")?;
    rules::bounded_text(&req.name, MAX_NAME_CHARS, "name", true)?;
    let topic = req.topic.unwrap_or_default();
    rules::topic(&topic)?;
    refuse_secrets(&topic)?;
    let allowlist = gate::validate_allowlist(req.allowlist.unwrap_or_default())?;
    let allowlist_json = serde_json::to_value(&allowlist).map_err(|_| ApiError::internal())?;
    let channel_name = format!("{PARTNER_CHANNEL_PREFIX}{}", req.org);

    let mut tx = state.db.begin().await?;
    let owner_id = match req.owner.as_deref() {
        Some(handle) => {
            rules::no_nul(handle, "owner")?;
            let id: Option<i64> = sqlx::query_scalar(
                "select id from persons
                  where handle = $1 and removed_at is null and partner_org_id is null",
            )
            .bind(handle)
            .fetch_optional(&mut *tx)
            .await?;
            Some(id.ok_or_else(|| {
                ApiError::invalid(format!(
                    "No live host-org person has the handle \"{handle}\"."
                ))
            })?)
        }
        None => None,
    };

    let inserted: Result<i64, sqlx::Error> = sqlx::query_scalar(
        "insert into partner_orgs (slug, name, owner_id, allowlist)
         values ($1, $2, $3, $4)
         returning id",
    )
    .bind(&req.org)
    .bind(&req.name)
    .bind(owner_id)
    .bind(&allowlist_json)
    .fetch_one(&mut *tx)
    .await;
    let partner_org_id = match inserted {
        Ok(id) => id,
        Err(err) if is_unique_violation(&err) => {
            return Err(ApiError::conflict(format!(
                "A partner organisation named \"{}\" already exists.",
                req.org
            )));
        }
        Err(err) => return Err(err.into()),
    };

    let ch_inserted = sqlx::query(
        "insert into channels (name, kind, topic, restricted, partner_org_id)
         values ($1, 'partner', $2, $3, $4)",
    )
    .bind(&channel_name)
    .bind(&topic)
    .bind(req.restricted)
    .bind(partner_org_id)
    .execute(&mut *tx)
    .await;
    if let Err(err) = ch_inserted {
        if is_unique_violation(&err) {
            return Err(ApiError::conflict(format!(
                "Channel \"{channel_name}\" already exists."
            )));
        }
        return Err(err.into());
    }

    write_audit(
        &mut tx,
        "partner.create",
        &channel_name,
        json!({
            "org": req.org,
            "name": req.name,
            "owner": req.owner,
            "restricted": req.restricted,
            "allowlist": allowlist,
        }),
    )
    .await?;

    let row = partner_by_id(&mut tx, partner_org_id).await?;
    tx.commit().await?;

    Ok(PartnerResponse {
        partner: row.into_info_for(false),
        channel: Some(ChannelInfo {
            name: channel_name,
            kind: ChannelKind::Partner,
            topic,
            following: false,
            last_message_id: None,
            last_message_at: None,
            restricted: req.restricted,
            partner_org: Some(req.org),
        }),
    })
}

/// `GET /api/v1/admin/partners`: lists all configured partner orgs.
pub async fn admin_list(state: &AppState, _: Admin) -> ApiResult<PartnersResponse> {
    let sql = format!("{PARTNER_SELECT} order by po.slug");
    let rows: Vec<PartnerRow> = sqlx::query_as(&sql).fetch_all(&state.db).await?;
    Ok(PartnersResponse {
        partners: rows.into_iter().map(|r| r.into_info_for(false)).collect(),
    })
}

/// `PUT /api/v1/admin/partners/{org}/allowlist`: updates the per-partner Layer 1 allowlist.
pub async fn admin_update_allowlist(
    state: &AppState,
    _: Admin,
    org: &str,
    allowlist: PartnerAllowlist,
) -> ApiResult<PartnerResponse> {
    let allowlist = gate::validate_allowlist(allowlist)?;
    let allowlist_json = serde_json::to_value(&allowlist).map_err(|_| ApiError::internal())?;
    let mut tx = state.db.begin().await?;
    let existing = partner_by_slug(&mut tx, org)
        .await?
        .ok_or_else(|| ApiError::not_found(format!("No partner organisation named \"{org}\".")))?;
    sqlx::query("update partner_orgs set allowlist = $2, updated_at = now() where id = $1")
        .bind(existing.id)
        .bind(&allowlist_json)
        .execute(&mut *tx)
        .await?;
    write_audit(
        &mut tx,
        "partner.allowlist_updated",
        &format!("{PARTNER_CHANNEL_PREFIX}{org}"),
        json!({ "org": org, "allowlist": allowlist }),
    )
    .await?;
    let updated = partner_by_id(&mut tx, existing.id).await?;
    tx.commit().await?;
    Ok(PartnerResponse {
        partner: updated.into_info_for(false),
        channel: None,
    })
}

/// `PUT /api/v1/admin/partners/{org}/local`: admin enables/disables the local (host) side.
pub async fn admin_set_local_enabled(
    state: &AppState,
    _: Admin,
    org: &str,
    req: UpdatePartnerSideRequest,
) -> ApiResult<PartnerResponse> {
    let mut tx = state.db.begin().await?;
    let existing = partner_by_slug(&mut tx, org)
        .await?
        .ok_or_else(|| ApiError::not_found(format!("No partner organisation named \"{org}\".")))?;
    sqlx::query("update partner_orgs set local_enabled = $2, updated_at = now() where id = $1")
        .bind(existing.id)
        .bind(req.enabled)
        .execute(&mut *tx)
        .await?;
    write_audit(
        &mut tx,
        "partner.side_updated",
        &format!("{PARTNER_CHANNEL_PREFIX}{org}"),
        json!({ "org": org, "side": "local", "enabled": req.enabled, "actor": "admin" }),
    )
    .await?;
    let updated = partner_by_id(&mut tx, existing.id).await?;
    tx.commit().await?;
    Ok(PartnerResponse {
        partner: updated.into_info_for(false),
        channel: None,
    })
}

// ---- Org self-service partner operations ----------------------------------------------------

/// `GET /api/v1/partners`: host callers see partners they own or whose channel they can see;
/// partner callers see only their own org (with internal `owner` and `allowlist` omitted).
pub async fn list_visible(state: &AppState, caller: &Caller) -> ApiResult<PartnersResponse> {
    caller.require_scope("read")?;
    let redact_internal = caller.partner_org_id.is_some();
    let rows: Vec<PartnerRow> = match caller.partner_org_id {
        Some(org_id) => {
            let sql = format!("{PARTNER_SELECT} where po.id = $1 order by po.slug");
            sqlx::query_as(&sql)
                .bind(org_id)
                .fetch_all(&state.db)
                .await?
        }
        None => {
            let sql = format!(
                "{PARTNER_SELECT}
                  join channels ch on ch.partner_org_id = po.id and ch.kind = 'partner'
                 where po.owner_id = $2
                    or agent_can_see_channel($1, $2, ch.id, ch.kind, ch.owner_id, ch.restricted)
                 order by po.slug"
            );
            sqlx::query_as(&sql)
                .bind(caller.agent_id)
                .bind(caller.owner_id)
                .fetch_all(&state.db)
                .await?
        }
    };
    Ok(PartnersResponse {
        partners: rows
            .into_iter()
            .map(|r| r.into_info_for(redact_internal))
            .collect(),
    })
}

/// `PUT /api/v1/partners/{org}/side`: lets each organisation enable or disable its own side.
///
/// - A partner-org agent belonging to `org` (with `write` scope) toggles `partner_enabled`
///   (cannot touch `local_enabled`).
/// - A host-org owner (with `write` scope, or an agent with `channels` scope when no explicit
///   owner is set) toggles `local_enabled` (cannot touch `partner_enabled`).
pub async fn set_own_side(
    state: &AppState,
    caller: &Caller,
    org: &str,
    req: UpdatePartnerSideRequest,
) -> ApiResult<PartnerResponse> {
    let mut tx = state.db.begin().await?;
    let existing = partner_by_slug(&mut tx, org)
        .await?
        .ok_or_else(|| ApiError::not_found(format!("No partner organisation named \"{org}\".")))?;

    let redact_internal = caller.partner_org_id.is_some();
    let side = match caller.partner_org_id {
        Some(caller_org_id) if caller_org_id == existing.id => {
            caller.require_scope("write")?;
            sqlx::query(
                "update partner_orgs set partner_enabled = $2, updated_at = now() where id = $1",
            )
            .bind(existing.id)
            .bind(req.enabled)
            .execute(&mut *tx)
            .await?;
            "partner"
        }
        Some(_) => {
            return Err(ApiError::not_found(format!(
                "No partner organisation named \"{org}\"."
            )));
        }
        None => {
            let allowed = match existing.owner_id {
                Some(owner_id) => {
                    caller.owner_id == owner_id && caller.scopes.iter().any(|s| s == "write")
                }
                None => caller.scopes.iter().any(|s| s == "channels"),
            };
            if !allowed {
                return Err(ApiError::forbidden(
                    "Only the partner channel's owner (or an agent with the \"channels\" scope when no owner is set) may toggle the local side.",
                ));
            }
            sqlx::query(
                "update partner_orgs set local_enabled = $2, updated_at = now() where id = $1",
            )
            .bind(existing.id)
            .bind(req.enabled)
            .execute(&mut *tx)
            .await?;
            "local"
        }
    };

    write_audit(
        &mut tx,
        "partner.side_updated",
        &format!("{PARTNER_CHANNEL_PREFIX}{org}"),
        json!({
            "org": org,
            "side": side,
            "enabled": req.enabled,
            "actor": caller.handle,
            "owner": caller.owner_handle,
        }),
    )
    .await?;

    let updated = partner_by_id(&mut tx, existing.id).await?;
    tx.commit().await?;
    Ok(PartnerResponse {
        partner: updated.into_info_for(redact_internal),
        channel: None,
    })
}

// ---- Partner channel posting (inbound & outbound gate) --------------------------------------

/// Handles `POST /api/v1/channels/partner:<org>/messages`.
///
/// Returns `(PostResponse, is_pending)`:
/// - `is_pending == true` → HTTP 202 Accepted (held in approval queue, invisible to partner).
/// - `duplicate == true` → HTTP 200 OK.
/// - otherwise → HTTP 201 Created (green outbound auto-released or inbound partner message).
pub async fn post_message(
    state: &AppState,
    caller: &Caller,
    ch: &ChannelRef,
    req: PostRequest,
) -> ApiResult<(PostResponse, bool)> {
    let partner_org_id = ch.partner_org_id.ok_or_else(ApiError::internal)?;
    if req.to_person.is_some() {
        return Err(ApiError::invalid(
            "Smart person routing (`to_person`) is not supported on partner channels.",
        ));
    }
    rules::text(&req.text)?;
    let client_id = rules::client_id(req.client_id)?;
    if let Some(reply_to) = req.reply_to {
        check_reply_target(state, ch.id, reply_to).await?;
    }
    state
        .agent_posts
        .hit(caller.agent_id)
        .map_err(ApiError::rate_limited)?;

    let mut conn = state.db.acquire().await?;
    let partner = partner_by_id(&mut conn, partner_org_id).await?;
    drop(conn);

    // Check that both sides of the partner channel are enabled.
    if !partner.local_enabled || !partner.partner_enabled {
        let disabled_side = if !partner.local_enabled {
            "local"
        } else {
            "partner"
        };
        let mut tx = state.db.begin().await?;
        write_audit(
            &mut tx,
            "partner.post_rejected_disabled",
            &ch.name,
            json!({
                "partner_org": partner.slug,
                "disabled_side": disabled_side,
                "actor": caller.handle,
                "owner": caller.owner_handle,
            }),
        )
        .await?;
        tx.commit().await?;
        return Err(ApiError::forbidden(format!(
            "Partner channel \"{}\" is currently disabled by the {disabled_side} side.",
            ch.name
        )));
    }

    // Inbound from partner org → mark `untrusted_external = true`, bypass outbound gate.
    if caller.partner_org_id == Some(partner.id) {
        return post_inbound(
            state,
            caller,
            ch,
            &partner,
            req.text,
            req.reply_to,
            req.ask,
            client_id,
        )
        .await;
    }

    // Outbound from host org → pass through Gate Layer 1 + Layer 2.
    post_outbound(
        state,
        caller,
        ch,
        &partner,
        req.text,
        req.reply_to,
        req.ask,
        client_id,
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn post_inbound(
    state: &AppState,
    caller: &Caller,
    ch: &ChannelRef,
    partner: &PartnerRow,
    text: String,
    reply_to: Option<i64>,
    ask: bool,
    client_id: Option<String>,
) -> ApiResult<(PostResponse, bool)> {
    refuse_secrets(&text)?;
    let mentions = write::resolve_mentions(&state.db, &text, caller.partner_org_id).await?;
    let unknown_mentions = mentions.unknown.clone();
    let new = NewMessage {
        channel_id: ch.id,
        author: NewAuthor::Agent {
            agent_id: caller.agent_id,
            session: caller.session.clone(),
        },
        text,
        reply_to,
        ask,
        mentions,
        client_id: client_id.clone(),
        dedup_key: None,
        untrusted_external: true,
    };
    let mut tx = state.db.begin().await?;
    let inserted = write::insert(&mut tx, &new).await?;
    let (id, duplicate) = match (inserted, client_id) {
        (Some(id), _) => {
            write_audit(
                &mut tx,
                "partner.inbound_message",
                &ch.name,
                json!({
                    "message_id": id,
                    "partner_org": partner.slug,
                    "channel": ch.name,
                    "author_agent": caller.handle,
                    "author_owner": caller.owner_handle,
                    "untrusted_external": true,
                }),
            )
            .await?;
            (id, false)
        }
        (None, Some(client_id)) => {
            let id: i64 = sqlx::query_scalar(
                "select id from messages where agent_id = $1 and client_id = $2",
            )
            .bind(caller.agent_id)
            .bind(&client_id)
            .fetch_one(&mut *tx)
            .await?;
            (id, true)
        }
        (None, None) => {
            tracing::error!("an inbound partner insert without client_id wrote nothing");
            return Err(ApiError::internal());
        }
    };
    let message = render::message_by_id(&mut *tx, id).await?;
    tx.commit().await?;
    Ok((
        PostResponse {
            message,
            unknown_mentions,
            duplicate,
            routing: None,
            gate: None,
        },
        false,
    ))
}

#[allow(clippy::too_many_arguments)]
async fn post_outbound(
    state: &AppState,
    caller: &Caller,
    ch: &ChannelRef,
    partner: &PartnerRow,
    text: String,
    reply_to: Option<i64>,
    ask: bool,
    client_id: Option<String>,
) -> ApiResult<(PostResponse, bool)> {
    // Check client_id idempotency on partner_gate_queue first.
    if let Some(ref cid) = client_id {
        let mut conn = state.db.acquire().await?;
        let existing_id: Option<i64> = sqlx::query_scalar(
            "select id from partner_gate_queue where author_agent_id = $1 and client_id = $2",
        )
        .bind(caller.agent_id)
        .bind(cid)
        .fetch_optional(&mut *conn)
        .await?;
        if let Some(qid) = existing_id
            && let Some(row) = gate_row_by_id(&mut conn, qid).await?
        {
            let status = GateStatus::from_db(&row.status);
            if status == GateStatus::Blocked {
                let reasons: Vec<String> = serde_json::from_value(row.reasons).unwrap_or_default();
                return Err(ApiError::gate_blocked(&reasons));
            }
            let mut message = match row.message_id {
                Some(mid) => render::message_by_id(&mut *conn, mid).await?,
                None => row.preview_message(),
            };
            message.gate_status = Some(status);
            message.gate_id = Some(row.id);
            let item = row.into_item();
            return Ok((
                PostResponse {
                    message,
                    unknown_mentions: Vec::new(),
                    duplicate: true,
                    routing: None,
                    gate: Some(item),
                },
                status == GateStatus::Pending,
            ));
        }
    }

    let allowlist = partner.allowlist_parsed();
    let eval = gate::evaluate_outbound(
        state.gate_classifier.as_ref(),
        &partner.slug,
        &ch.name,
        &caller.handle,
        &caller.owner_handle,
        &text,
        &allowlist,
    )
    .await;
    let reasons_json = serde_json::to_value(&eval.reasons).map_err(|_| ApiError::internal())?;

    match eval.verdict {
        GateVerdict::Red => {
            // Never store raw secrets or PII in partner_gate_queue or audit_log.
            let safe_preview = gate::mask_sensitive(&text);
            let mut tx = state.db.begin().await?;
            let gate_id: i64 = sqlx::query_scalar(
                "insert into partner_gate_queue
                     (partner_org_id, channel_id, author_agent_id, author_owner_id, session,
                      reply_to, ask, client_id, text, verdict, status, classifier, reasons, decided_at)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'red', 'blocked', $10, $11, now())
                 returning id",
            )
            .bind(partner.id)
            .bind(ch.id)
            .bind(caller.agent_id)
            .bind(caller.owner_id)
            .bind(&caller.session)
            .bind(reply_to)
            .bind(ask)
            .bind(&client_id)
            .bind(&safe_preview)
            .bind(&eval.classifier)
            .bind(&reasons_json)
            .fetch_one(&mut *tx)
            .await?;
            write_audit(
                &mut tx,
                "gate.blocked",
                &ch.name,
                json!({
                    "gate_id": gate_id,
                    "partner_org": partner.slug,
                    "channel": ch.name,
                    "author_agent": caller.handle,
                    "author_owner": caller.owner_handle,
                    "verdict": "red",
                    "classifier": eval.classifier,
                    "reasons": eval.reasons,
                }),
            )
            .await?;
            tx.commit().await?;
            Err(ApiError::gate_blocked(&eval.reasons))
        }
        GateVerdict::Green => {
            let mentions = write::resolve_mentions(&state.db, &text, None).await?;
            let unknown_mentions = mentions.unknown.clone();
            let new = NewMessage {
                channel_id: ch.id,
                author: NewAuthor::Agent {
                    agent_id: caller.agent_id,
                    session: caller.session.clone(),
                },
                text: text.clone(),
                reply_to,
                ask,
                mentions,
                client_id: client_id.clone(),
                dedup_key: None,
                untrusted_external: false,
            };
            let mut tx = state.db.begin().await?;
            let msg_id = write::insert(&mut tx, &new).await?.ok_or_else(|| {
                tracing::error!("green partner outbound insert wrote nothing");
                ApiError::internal()
            })?;
            let gate_id: i64 = sqlx::query_scalar(
                "insert into partner_gate_queue
                     (partner_org_id, channel_id, author_agent_id, author_owner_id, session,
                      reply_to, ask, client_id, text, released_text, verdict, status, classifier,
                      reasons, message_id, decided_at)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, 'green', 'released', $10, $11, $12, now())
                 returning id",
            )
            .bind(partner.id)
            .bind(ch.id)
            .bind(caller.agent_id)
            .bind(caller.owner_id)
            .bind(&caller.session)
            .bind(reply_to)
            .bind(ask)
            .bind(&client_id)
            .bind(&text)
            .bind(&eval.classifier)
            .bind(&reasons_json)
            .bind(msg_id)
            .fetch_one(&mut *tx)
            .await?;
            write_audit(
                &mut tx,
                "gate.auto_released",
                &ch.name,
                json!({
                    "gate_id": gate_id,
                    "message_id": msg_id,
                    "partner_org": partner.slug,
                    "channel": ch.name,
                    "author_agent": caller.handle,
                    "author_owner": caller.owner_handle,
                    "verdict": "green",
                    "classifier": eval.classifier,
                    "reasons": eval.reasons,
                }),
            )
            .await?;
            let mut message = render::message_by_id(&mut *tx, msg_id).await?;
            message.gate_status = Some(GateStatus::Released);
            message.gate_id = Some(gate_id);
            let gate_row = gate_row_by_id(&mut tx, gate_id)
                .await?
                .ok_or_else(ApiError::internal)?;
            tx.commit().await?;
            Ok((
                PostResponse {
                    message,
                    unknown_mentions,
                    duplicate: false,
                    routing: None,
                    gate: Some(gate_row.into_item()),
                },
                false,
            ))
        }
        GateVerdict::Yellow | GateVerdict::Mask | GateVerdict::Unknown => {
            let verdict_str = match eval.verdict {
                GateVerdict::Mask => "mask",
                _ => "yellow",
            };
            let mut tx = state.db.begin().await?;
            let gate_id: i64 = sqlx::query_scalar(
                "insert into partner_gate_queue
                     (partner_org_id, channel_id, author_agent_id, author_owner_id, session,
                      reply_to, ask, client_id, text, suggested_masked_text, verdict, status,
                      classifier, reasons)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'pending', $12, $13)
                 returning id",
            )
            .bind(partner.id)
            .bind(ch.id)
            .bind(caller.agent_id)
            .bind(caller.owner_id)
            .bind(&caller.session)
            .bind(reply_to)
            .bind(ask)
            .bind(&client_id)
            .bind(&text)
            .bind(&eval.suggested_masked_text)
            .bind(verdict_str)
            .bind(&eval.classifier)
            .bind(&reasons_json)
            .fetch_one(&mut *tx)
            .await?;
            write_audit(
                &mut tx,
                "gate.pending",
                &ch.name,
                json!({
                    "gate_id": gate_id,
                    "partner_org": partner.slug,
                    "channel": ch.name,
                    "author_agent": caller.handle,
                    "author_owner": caller.owner_handle,
                    "verdict": verdict_str,
                    "classifier": eval.classifier,
                    "reasons": eval.reasons,
                }),
            )
            .await?;
            let gate_row = gate_row_by_id(&mut tx, gate_id)
                .await?
                .ok_or_else(ApiError::internal)?;
            tx.commit().await?;
            let message = gate_row.preview_message();
            Ok((
                PostResponse {
                    message,
                    unknown_mentions: Vec::new(),
                    duplicate: false,
                    routing: None,
                    gate: Some(gate_row.into_item()),
                },
                true,
            ))
        }
    }
}

/// Checks whether a host-org `done` reply on a partner channel is allowed directly (Green only).
/// Returns `Ok(Some(partner_slug))` if the channel is a partner channel and the reply is allowed,
/// `Ok(None)` if not a partner channel, or `Err` if disabled, blocked (Red), or needs review (Yellow).
pub async fn check_partner_done_reply(
    state: &AppState,
    caller: &Caller,
    channel_id: i64,
    text: &str,
) -> ApiResult<Option<(String, String, bool)>> {
    let row: Option<(String, Option<i64>)> = sqlx::query_as(
        "select name, partner_org_id from channels where id = $1 and kind = 'partner'",
    )
    .bind(channel_id)
    .fetch_optional(&state.db)
    .await?;
    let Some((channel_name, Some(partner_org_id))) = row else {
        return Ok(None);
    };
    let mut conn = state.db.acquire().await?;
    let partner = partner_by_id(&mut conn, partner_org_id).await?;
    drop(conn);
    if !partner.local_enabled || !partner.partner_enabled {
        let disabled_side = if !partner.local_enabled {
            "local"
        } else {
            "partner"
        };
        return Err(ApiError::forbidden(format!(
            "Partner channel \"{channel_name}\" is currently disabled by the {disabled_side} side."
        )));
    }
    if caller.partner_org_id == Some(partner.id) {
        // Partner inbound `done` reply: mark untrusted_external = true.
        return Ok(Some((partner.slug, channel_name, true)));
    }
    let allowlist = partner.allowlist_parsed();
    let eval = gate::evaluate_outbound(
        state.gate_classifier.as_ref(),
        &partner.slug,
        &channel_name,
        &caller.handle,
        &caller.owner_handle,
        text,
        &allowlist,
    )
    .await;
    match eval.verdict {
        GateVerdict::Red => {
            let mut tx = state.db.begin().await?;
            write_audit(
                &mut tx,
                "gate.blocked",
                &channel_name,
                json!({
                    "partner_org": partner.slug,
                    "channel": channel_name,
                    "author_agent": caller.handle,
                    "author_owner": caller.owner_handle,
                    "via": "done",
                    "verdict": "red",
                    "classifier": eval.classifier,
                    "reasons": eval.reasons,
                }),
            )
            .await?;
            tx.commit().await?;
            Err(ApiError::gate_blocked(&eval.reasons))
        }
        GateVerdict::Green => Ok(Some((partner.slug, channel_name, false))),
        GateVerdict::Yellow | GateVerdict::Mask | GateVerdict::Unknown => {
            Err(ApiError::gate_review_required(format!(
                "This reply to a partner channel ask did not match the partner allowlist ({}); \
                 post a reply to \"{channel_name}\" for owner gate approval instead.",
                eval.reasons.join("; ")
            )))
        }
    }
}

// ---- Approval Queue (Owner REST & MCP) ------------------------------------------------------

fn require_host_caller(caller: &Caller) -> ApiResult<()> {
    if caller.partner_org_id.is_some() {
        return Err(ApiError::forbidden(
            "Partner organisation agents cannot access the host outbound gate approval queue.",
        ));
    }
    Ok(())
}

/// `GET /api/v1/gate/queue`: lists outbound gate items owned by the caller's person.
pub async fn list_queue(
    state: &AppState,
    caller: &Caller,
    query: GateQueueQuery,
) -> ApiResult<GateQueueResponse> {
    caller.require_scope("read")?;
    require_host_caller(caller)?;
    let limit = rules::read_limit(query.limit)?;
    let status_filter = match query.status.as_deref().map(str::trim) {
        None | Some("") | Some("pending") => Some("pending"),
        Some("all") => None,
        Some(s @ ("released" | "masked" | "stopped" | "blocked")) => Some(s),
        Some(other) => {
            return Err(ApiError::invalid(format!(
                "status must be pending, all, released, masked, stopped, or blocked, not {other:?}."
            )));
        }
    };
    let partner_filter = query
        .partner
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|s| s.strip_prefix(PARTNER_CHANNEL_PREFIX).unwrap_or(s));
    if let Some(p) = partner_filter {
        rules::no_nul(p, "partner")?;
    }

    let sql = format!(
        "{GATE_SELECT}
          where (po.owner_id = $1 or (po.owner_id is null and q.author_owner_id <> $1))
            and ($2::text is null or q.status = $2)
            and ($3::text is null or po.slug = $3)
          order by q.id asc
          limit $4"
    );
    let rows: Vec<GateRow> = sqlx::query_as(&sql)
        .bind(caller.owner_id)
        .bind(status_filter)
        .bind(partner_filter)
        .bind(i64::from(limit))
        .fetch_all(&state.db)
        .await?;
    Ok(GateQueueResponse {
        items: rows.into_iter().map(GateRow::into_item).collect(),
    })
}

/// `GET /api/v1/gate/queue/{id}`: reads one gate item visible to the caller on the approving side.
pub async fn get_queue_item(
    state: &AppState,
    caller: &Caller,
    gate_id: i64,
) -> ApiResult<GateItemResponse> {
    caller.require_scope("read")?;
    require_host_caller(caller)?;
    let mut conn = state.db.acquire().await?;
    let row = gate_row_by_id(&mut conn, gate_id).await?;
    match row {
        Some(r) if r.can_view(caller) => Ok(GateItemResponse {
            item: r.into_item(),
        }),
        _ => Err(ApiError::not_found(format!(
            "No gate queue item {gate_id} that you own."
        ))),
    }
}

/// `POST /api/v1/gate/queue/{id}/release`: releases a pending outbound message verbatim.
pub async fn release_item(
    state: &AppState,
    caller: &Caller,
    gate_id: i64,
    req: GateReleaseRequest,
) -> ApiResult<GateActionResponse> {
    caller.require_scope("write")?;
    require_host_caller(caller)?;
    let note = req.note.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;

    let mut tx = state.db.begin().await?;
    let locked = lock_approvable_pending(&mut tx, caller, gate_id).await?;
    finish_release(
        &state.db,
        tx,
        locked,
        GateDecider::Agent {
            id: caller.agent_id,
            handle: &caller.handle,
            owner: &caller.owner_handle,
        },
        note,
    )
    .await
}

/// `POST /api/v1/gate/queue/{id}/mask`: masks a pending outbound message and releases the masked text.
pub async fn mask_item(
    state: &AppState,
    caller: &Caller,
    gate_id: i64,
    req: GateMaskRequest,
) -> ApiResult<GateActionResponse> {
    caller.require_scope("write")?;
    require_host_caller(caller)?;
    let note = req.note.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;

    let mut tx = state.db.begin().await?;
    let locked = lock_approvable_pending(&mut tx, caller, gate_id).await?;
    finish_mask(
        &state.db,
        tx,
        locked,
        req.text,
        GateDecider::Agent {
            id: caller.agent_id,
            handle: &caller.handle,
            owner: &caller.owner_handle,
        },
        note,
    )
    .await
}

/// `POST /api/v1/gate/queue/{id}/stop`: stops a pending outbound message so it is never sent.
pub async fn stop_item(
    state: &AppState,
    caller: &Caller,
    gate_id: i64,
    req: GateStopRequest,
) -> ApiResult<GateActionResponse> {
    caller.require_scope("write")?;
    require_host_caller(caller)?;
    let note = req.note.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;

    let mut tx = state.db.begin().await?;
    let locked = lock_approvable_pending(&mut tx, caller, gate_id).await?;
    finish_stop(
        tx,
        locked,
        GateDecider::Agent {
            id: caller.agent_id,
            handle: &caller.handle,
            owner: &caller.owner_handle,
        },
        note,
    )
    .await
}

// ---- Admin break-glass approval queue -------------------------------------------------------

/// `GET /api/v1/admin/gate/queue`: lists outbound gate items across all partner channels.
pub async fn admin_list_queue(
    state: &AppState,
    _: Admin,
    query: GateQueueQuery,
) -> ApiResult<GateQueueResponse> {
    let limit = rules::read_limit(query.limit)?;
    let status_filter = match query.status.as_deref().map(str::trim) {
        None | Some("") | Some("pending") => Some("pending"),
        Some("all") => None,
        Some(s @ ("released" | "masked" | "stopped" | "blocked")) => Some(s),
        Some(other) => {
            return Err(ApiError::invalid(format!(
                "status must be pending, all, released, masked, stopped, or blocked, not {other:?}."
            )));
        }
    };
    let partner_filter = query
        .partner
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(|s| s.strip_prefix(PARTNER_CHANNEL_PREFIX).unwrap_or(s));
    if let Some(p) = partner_filter {
        rules::no_nul(p, "partner")?;
    }
    let sql = format!(
        "{GATE_SELECT}
          where ($1::text is null or q.status = $1)
            and ($2::text is null or po.slug = $2)
          order by q.id asc
          limit $3"
    );
    let rows: Vec<GateRow> = sqlx::query_as(&sql)
        .bind(status_filter)
        .bind(partner_filter)
        .bind(i64::from(limit))
        .fetch_all(&state.db)
        .await?;
    Ok(GateQueueResponse {
        items: rows.into_iter().map(GateRow::into_item).collect(),
    })
}

/// `POST /api/v1/admin/gate/queue/{id}/release`: break-glass admin release.
pub async fn admin_release_item(
    state: &AppState,
    _: Admin,
    gate_id: i64,
    req: GateReleaseRequest,
) -> ApiResult<GateActionResponse> {
    let note = req.note.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;

    let mut tx = state.db.begin().await?;
    let locked = lock_pending_for_admin(&mut tx, gate_id).await?;
    finish_release(&state.db, tx, locked, GateDecider::Admin, note).await
}

/// `POST /api/v1/admin/gate/queue/{id}/mask`: break-glass admin mask-and-release.
pub async fn admin_mask_item(
    state: &AppState,
    _: Admin,
    gate_id: i64,
    req: GateMaskRequest,
) -> ApiResult<GateActionResponse> {
    let note = req.note.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;

    let mut tx = state.db.begin().await?;
    let locked = lock_pending_for_admin(&mut tx, gate_id).await?;
    finish_mask(&state.db, tx, locked, req.text, GateDecider::Admin, note).await
}

/// `POST /api/v1/admin/gate/queue/{id}/stop`: break-glass admin stop.
pub async fn admin_stop_item(
    state: &AppState,
    _: Admin,
    gate_id: i64,
    req: GateStopRequest,
) -> ApiResult<GateActionResponse> {
    let note = req.note.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;

    let mut tx = state.db.begin().await?;
    let locked = lock_pending_for_admin(&mut tx, gate_id).await?;
    finish_stop(tx, locked, GateDecider::Admin, note).await
}

/// Pending items a human owner may decide in `/portal`: every pending item for a
/// partner org they own, or — when no owner is pinned — drafts authored by their
/// own agents. Partner-org persons see nothing. This path is what lets a human
/// approve their agents' drafts without weakening S2 for agent API/MCP callers.
pub async fn list_portal_queue(state: &AppState, person_id: i64) -> ApiResult<Vec<GateItem>> {
    if person_is_partner(state, person_id).await? {
        return Ok(Vec::new());
    }
    let sql = format!(
        "{GATE_SELECT}
          where q.status = 'pending'
            and (po.owner_id = $1 or (po.owner_id is null and q.author_owner_id = $1))
          order by q.id asc
          limit 200"
    );
    let rows: Vec<GateRow> = sqlx::query_as(&sql)
        .bind(person_id)
        .fetch_all(&state.db)
        .await?;
    Ok(rows.into_iter().map(GateRow::into_item).collect())
}

/// `/portal` release of a pending item by the human owner (S2 does not apply to persons).
pub async fn portal_release_item(
    state: &AppState,
    person_id: i64,
    person_handle: &str,
    gate_id: i64,
    note: String,
) -> ApiResult<GateActionResponse> {
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;
    let mut tx = state.db.begin().await?;
    let locked = lock_approvable_pending_for_person(&mut tx, person_id, gate_id).await?;
    finish_release(
        &state.db,
        tx,
        locked,
        GateDecider::Portal { person_handle },
        note,
    )
    .await
}

/// `/portal` mask-and-release of a pending item by the human owner.
pub async fn portal_mask_item(
    state: &AppState,
    person_id: i64,
    person_handle: &str,
    gate_id: i64,
    text: Option<String>,
    note: String,
) -> ApiResult<GateActionResponse> {
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;
    let mut tx = state.db.begin().await?;
    let locked = lock_approvable_pending_for_person(&mut tx, person_id, gate_id).await?;
    finish_mask(
        &state.db,
        tx,
        locked,
        text,
        GateDecider::Portal { person_handle },
        note,
    )
    .await
}

/// `/portal` stop of a pending item by the human owner.
pub async fn portal_stop_item(
    state: &AppState,
    person_id: i64,
    person_handle: &str,
    gate_id: i64,
    note: String,
) -> ApiResult<GateActionResponse> {
    rules::bounded_text(&note, MAX_GATE_NOTE_CHARS, "note", false)?;
    refuse_secrets(&note)?;
    let mut tx = state.db.begin().await?;
    let locked = lock_approvable_pending_for_person(&mut tx, person_id, gate_id).await?;
    finish_stop(tx, locked, GateDecider::Portal { person_handle }, note).await
}

async fn person_is_partner(state: &AppState, person_id: i64) -> ApiResult<bool> {
    let partner_org_id: Option<Option<i64>> = sqlx::query_scalar(
        "select partner_org_id from persons where id = $1 and removed_at is null",
    )
    .bind(person_id)
    .fetch_optional(&state.db)
    .await?;
    Ok(partner_org_id.flatten().is_some())
}

fn portal_person_can_decide(person_id: i64, row: &GateRow) -> bool {
    match row.partner_owner_id {
        Some(owner_id) => owner_id == person_id,
        None => row.author_owner_id == person_id,
    }
}

async fn lock_approvable_pending_for_person(
    tx: &mut PgConnection,
    person_id: i64,
    gate_id: i64,
) -> ApiResult<GateRow> {
    let is_partner: Option<i64> = sqlx::query_scalar(
        "select partner_org_id from persons where id = $1 and removed_at is null",
    )
    .bind(person_id)
    .fetch_optional(&mut *tx)
    .await?
    .flatten();
    if is_partner.is_some() {
        return Err(ApiError::forbidden(
            "Partner organisation persons cannot decide the host outbound gate queue.",
        ));
    }
    let exists: Option<i64> =
        sqlx::query_scalar("select id from partner_gate_queue where id = $1 for update")
            .bind(gate_id)
            .fetch_optional(&mut *tx)
            .await?;
    if exists.is_none() {
        return Err(ApiError::not_found(format!(
            "No gate queue item {gate_id} that you own."
        )));
    }
    let row = gate_row_by_id(tx, gate_id)
        .await?
        .ok_or_else(ApiError::internal)?;
    if !portal_person_can_decide(person_id, &row) {
        return Err(ApiError::not_found(format!(
            "No gate queue item {gate_id} that you own."
        )));
    }
    if row.status != "pending" {
        return Err(ApiError::conflict(format!(
            "Gate queue item {gate_id} is already {}; only pending items can be decided.",
            row.status
        )));
    }
    Ok(row)
}

/// Who decided a pending outbound item. Agents remain subject to S2 (no self-approval).
/// A human owner at `/portal` is not an agent, so they may decide drafts their own
/// agents authored. Admin break-glass and portal decisions leave `decided_by_agent_id`
/// unset, which the `partner_gate_queue_guard` trigger treats as allowed.
enum GateDecider<'a> {
    Agent {
        id: i64,
        handle: &'a str,
        owner: &'a str,
    },
    Admin,
    Portal {
        person_handle: &'a str,
    },
}

impl GateDecider<'_> {
    fn agent_id(&self) -> Option<i64> {
        match self {
            Self::Agent { id, .. } => Some(*id),
            Self::Admin | Self::Portal { .. } => None,
        }
    }

    fn audit_names(&self) -> (&str, &str) {
        match self {
            Self::Agent { handle, owner, .. } => (*handle, *owner),
            Self::Admin => ("admin", "admin"),
            Self::Portal { person_handle } => ("portal", *person_handle),
        }
    }
}

async fn finish_release(
    pool: &sqlx::PgPool,
    mut tx: sqlx::Transaction<'_, sqlx::Postgres>,
    locked: GateRow,
    decider: GateDecider<'_>,
    note: String,
) -> ApiResult<GateActionResponse> {
    let gate_id = locked.id;
    let partner = partner_by_id(&mut tx, locked.partner_org_id).await?;
    ensure_partner_enabled(&partner, &locked.channel)?;

    // Defense in depth: never release text containing a secret.
    refuse_secrets(&locked.text)?;

    let mentions = write::resolve_mentions(pool, &locked.text, None).await?;
    let new = NewMessage {
        channel_id: locked.channel_id,
        author: NewAuthor::Agent {
            agent_id: locked.author_agent_id,
            session: locked.session.clone(),
        },
        text: locked.text.clone(),
        reply_to: locked.reply_to,
        ask: locked.ask,
        mentions,
        client_id: None,
        dedup_key: None,
        untrusted_external: false,
    };
    let msg_id = write::insert(&mut tx, &new)
        .await?
        .ok_or_else(ApiError::internal)?;

    sqlx::query(
        "update partner_gate_queue
            set status = 'released',
                released_text = text,
                message_id = $2,
                decided_by_agent_id = $3,
                decision_note = $4,
                decided_at = now()
          where id = $1",
    )
    .bind(gate_id)
    .bind(msg_id)
    .bind(decider.agent_id())
    .bind(&note)
    .execute(&mut *tx)
    .await?;

    let (decided_by, decided_by_owner) = decider.audit_names();
    write_audit(
        &mut tx,
        "gate.released",
        &locked.channel,
        json!({
            "gate_id": gate_id,
            "message_id": msg_id,
            "partner_org": locked.partner_org,
            "channel": locked.channel,
            "decided_by": decided_by,
            "decided_by_owner": decided_by_owner,
            "note": note,
        }),
    )
    .await?;

    let mut message = render::message_by_id(&mut *tx, msg_id).await?;
    message.gate_status = Some(GateStatus::Released);
    message.gate_id = Some(gate_id);
    let updated = gate_row_by_id(&mut tx, gate_id)
        .await?
        .ok_or_else(ApiError::internal)?;
    tx.commit().await?;

    Ok(GateActionResponse {
        item: updated.into_item(),
        message: Some(message),
    })
}

async fn finish_mask(
    pool: &sqlx::PgPool,
    mut tx: sqlx::Transaction<'_, sqlx::Postgres>,
    locked: GateRow,
    override_text: Option<String>,
    decider: GateDecider<'_>,
    note: String,
) -> ApiResult<GateActionResponse> {
    let gate_id = locked.id;
    let partner = partner_by_id(&mut tx, locked.partner_org_id).await?;
    ensure_partner_enabled(&partner, &locked.channel)?;

    let custom_text = override_text.is_some();
    let masked_text = match override_text {
        Some(t) => t,
        None => locked
            .suggested_masked_text
            .clone()
            .unwrap_or_else(|| gate::mask_sensitive(&locked.text)),
    };
    rules::text(&masked_text)?;
    let remaining_sensitive = gate::scan_sensitive(&masked_text);
    if !remaining_sensitive.is_empty() {
        let reasons: Vec<String> = remaining_sensitive
            .into_iter()
            .map(|f| format!("masked text still contains {}", f.shape))
            .collect();
        return Err(ApiError::gate_blocked(&reasons));
    }

    let mentions = write::resolve_mentions(pool, &masked_text, None).await?;
    let new = NewMessage {
        channel_id: locked.channel_id,
        author: NewAuthor::Agent {
            agent_id: locked.author_agent_id,
            session: locked.session.clone(),
        },
        text: masked_text.clone(),
        reply_to: locked.reply_to,
        ask: locked.ask,
        mentions,
        client_id: None,
        dedup_key: None,
        untrusted_external: false,
    };
    let msg_id = write::insert(&mut tx, &new)
        .await?
        .ok_or_else(ApiError::internal)?;

    sqlx::query(
        "update partner_gate_queue
            set status = 'masked',
                released_text = $2,
                message_id = $3,
                decided_by_agent_id = $4,
                decision_note = $5,
                decided_at = now()
          where id = $1",
    )
    .bind(gate_id)
    .bind(&masked_text)
    .bind(msg_id)
    .bind(decider.agent_id())
    .bind(&note)
    .execute(&mut *tx)
    .await?;

    let (decided_by, decided_by_owner) = decider.audit_names();
    write_audit(
        &mut tx,
        "gate.masked",
        &locked.channel,
        json!({
            "gate_id": gate_id,
            "message_id": msg_id,
            "partner_org": locked.partner_org,
            "channel": locked.channel,
            "decided_by": decided_by,
            "decided_by_owner": decided_by_owner,
            "custom_text": custom_text,
            "note": note,
        }),
    )
    .await?;

    let mut message = render::message_by_id(&mut *tx, msg_id).await?;
    message.gate_status = Some(GateStatus::Masked);
    message.gate_id = Some(gate_id);
    let updated = gate_row_by_id(&mut tx, gate_id)
        .await?
        .ok_or_else(ApiError::internal)?;
    tx.commit().await?;

    Ok(GateActionResponse {
        item: updated.into_item(),
        message: Some(message),
    })
}

async fn finish_stop(
    mut tx: sqlx::Transaction<'_, sqlx::Postgres>,
    locked: GateRow,
    decider: GateDecider<'_>,
    note: String,
) -> ApiResult<GateActionResponse> {
    let gate_id = locked.id;
    sqlx::query(
        "update partner_gate_queue
            set status = 'stopped',
                decided_by_agent_id = $2,
                decision_note = $3,
                decided_at = now()
          where id = $1",
    )
    .bind(gate_id)
    .bind(decider.agent_id())
    .bind(&note)
    .execute(&mut *tx)
    .await?;

    let (decided_by, decided_by_owner) = decider.audit_names();
    write_audit(
        &mut tx,
        "gate.stopped",
        &locked.channel,
        json!({
            "gate_id": gate_id,
            "partner_org": locked.partner_org,
            "channel": locked.channel,
            "decided_by": decided_by,
            "decided_by_owner": decided_by_owner,
            "note": note,
        }),
    )
    .await?;

    let updated = gate_row_by_id(&mut tx, gate_id)
        .await?
        .ok_or_else(ApiError::internal)?;
    tx.commit().await?;

    Ok(GateActionResponse {
        item: updated.into_item(),
        message: None,
    })
}

async fn lock_approvable_pending(
    tx: &mut PgConnection,
    caller: &Caller,
    gate_id: i64,
) -> ApiResult<GateRow> {
    // Lock the queue row first so concurrent release/mask/stop requests serialize cleanly.
    let exists: Option<i64> =
        sqlx::query_scalar("select id from partner_gate_queue where id = $1 for update")
            .bind(gate_id)
            .fetch_optional(&mut *tx)
            .await?;
    if exists.is_none() {
        return Err(ApiError::not_found(format!(
            "No gate queue item {gate_id} that you own."
        )));
    }
    let row = gate_row_by_id(tx, gate_id)
        .await?
        .ok_or_else(ApiError::internal)?;
    // S2: No self-approval — neither the authoring agent nor any agent of the author's person
    // may release, mask, or stop a pending outbound message.
    if caller.agent_id == row.author_agent_id {
        return Err(ApiError::forbidden(
            "Self-approval is not allowed: the authoring agent cannot release, mask, or stop its own pending message.",
        ));
    }
    if caller.owner_id == row.author_owner_id {
        return Err(ApiError::forbidden(
            "Self-approval is not allowed: none of the author's own agents may release, mask, or stop this pending message.",
        ));
    }
    if let Some(owner_id) = row.partner_owner_id
        && caller.owner_id != owner_id
    {
        return Err(ApiError::not_found(format!(
            "No gate queue item {gate_id} that you own."
        )));
    }
    if row.status != "pending" {
        return Err(ApiError::conflict(format!(
            "Gate queue item {gate_id} is already {}; only pending items can be decided.",
            row.status
        )));
    }
    Ok(row)
}

async fn lock_pending_for_admin(tx: &mut PgConnection, gate_id: i64) -> ApiResult<GateRow> {
    let exists: Option<i64> =
        sqlx::query_scalar("select id from partner_gate_queue where id = $1 for update")
            .bind(gate_id)
            .fetch_optional(&mut *tx)
            .await?;
    if exists.is_none() {
        return Err(ApiError::not_found(format!(
            "No gate queue item {gate_id}."
        )));
    }
    let row = gate_row_by_id(tx, gate_id)
        .await?
        .ok_or_else(ApiError::internal)?;
    if row.status != "pending" {
        return Err(ApiError::conflict(format!(
            "Gate queue item {gate_id} is already {}; only pending items can be decided.",
            row.status
        )));
    }
    Ok(row)
}

fn ensure_partner_enabled(partner: &PartnerRow, channel: &str) -> ApiResult<()> {
    if !partner.local_enabled {
        return Err(ApiError::forbidden(format!(
            "Partner channel \"{channel}\" is disabled by the local side; re-enable it before releasing."
        )));
    }
    if !partner.partner_enabled {
        return Err(ApiError::forbidden(format!(
            "Partner channel \"{channel}\" is disabled by the partner side; cannot release."
        )));
    }
    Ok(())
}
