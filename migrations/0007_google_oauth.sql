-- Google Workspace OAuth 2.1 broker (RFC 7591 clients, PKCE flows, auth codes,
-- SHA-256 hashed access/refresh token families) and human portal web sessions.

create table oauth_clients (
    client_id     text primary key,
    client_name   text not null default '' check (char_length(client_name) <= 100),
    redirect_uris jsonb not null,
    created_at    timestamptz not null default now()
);

create table oauth_flows (
    id              text primary key,
    flow_kind       text not null check (flow_kind in ('oauth', 'portal')),
    client_id       text references oauth_clients (client_id),
    redirect_uri    text,
    client_state    text,
    code_challenge  text,
    resource        text,
    scopes          jsonb not null default '[]'::jsonb,
    google_verifier text not null,
    nonce           text not null,
    expires_at      timestamptz not null,
    created_at      timestamptz not null default now(),
    check (
        (flow_kind = 'portal' and client_id is null and redirect_uri is null and code_challenge is null)
        or (flow_kind = 'oauth' and client_id is not null and redirect_uri is not null and code_challenge is not null)
    )
);
create index oauth_flows_expires on oauth_flows (expires_at);

create table oauth_codes (
    code_hash      bytea primary key check (octet_length(code_hash) = 32),
    client_id      text not null references oauth_clients (client_id),
    redirect_uri   text not null,
    code_challenge text not null,
    resource       text,
    person_id      bigint not null references persons (id),
    agent_id       bigint not null references agents (id),
    scopes         jsonb not null default '[]'::jsonb,
    expires_at     timestamptz not null,
    used_at        timestamptz
);
create index oauth_codes_expires on oauth_codes (expires_at);

create table oauth_tokens (
    id                 bigserial primary key,
    family_id          text not null,
    access_hash        bytea not null unique check (octet_length(access_hash) = 32),
    refresh_hash       bytea not null unique check (octet_length(refresh_hash) = 32),
    client_id          text not null references oauth_clients (client_id),
    person_id          bigint not null references persons (id),
    agent_id           bigint not null references agents (id),
    scopes             jsonb not null default '[]'::jsonb,
    access_expires_at  timestamptz not null,
    refresh_expires_at timestamptz not null,
    revoked_at         timestamptz,
    created_at         timestamptz not null default now()
);
create index oauth_tokens_family on oauth_tokens (family_id);
create index oauth_tokens_agent on oauth_tokens (agent_id);
create index oauth_tokens_person on oauth_tokens (person_id);

create table web_sessions (
    token_hash bytea primary key check (octet_length(token_hash) = 32),
    person_id  bigint not null references persons (id),
    csrf_token text not null,
    expires_at timestamptz not null,
    created_at timestamptz not null default now()
);
create index web_sessions_person on web_sessions (person_id);
create index web_sessions_expires on web_sessions (expires_at);
