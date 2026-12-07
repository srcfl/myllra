-- Which agent a Google sign-in acts as. A client that signs a person in through the Google broker
-- (`/oauth/authorize`) may name the agent it wants (`requested_agent`). One that cannot, such as a
-- custom connector in claude.ai, leaves the person to pick it on a page after Google, when they
-- have more than one agent to pick from. SPEC.md, "Google sign-in: which agent".

alter table oauth_flows add column requested_agent text;
alter table oauth_flows add constraint oauth_flows_requested_agent check (
    requested_agent is null
    or (flow_kind = 'oauth' and char_length(requested_agent) between 1 and 32));

-- The callback deletes its flow, so a pick that waits for the person needs a row of its own: what
-- the flow needs to issue its code, and the person Google vouched for. The page carries a one-time
-- id, kept here only as its SHA-256, and a CSRF token beside it. The row goes when it is used or
-- run out; the next sign-in that offers a pick also clears the ones that ran out.
create table oauth_agent_choices (
    id_hash        bytea primary key check (octet_length(id_hash) = 32),
    csrf_token     text not null,
    client_id      text not null references oauth_clients (client_id),
    redirect_uri   text not null,
    client_state   text,
    code_challenge text not null,
    resource       text,
    scopes         jsonb not null default '[]'::jsonb,
    person_id      bigint not null references persons (id),
    expires_at     timestamptz not null,
    created_at     timestamptz not null default now()
);
create index oauth_agent_choices_expires on oauth_agent_choices (expires_at);
