-- The rows the Google broker leaves behind go once they can never be used again (SPEC.md, "Limits
-- & Security"): flows, picks, codes and portal sessions that ran out, token families none of whose
-- tokens can be used, and registered clients that never got a code. Anyone may register a client,
-- so an unused one goes after a day; one that got a code stays for good, since a connector such
-- as claude.ai's registers once and keeps its client_id. used_at is when a client first got a
-- code, null while it has none. The indexes on client_id let a client go without a scan of every
-- table that names it.

alter table oauth_clients add column used_at timestamptz;
create index oauth_clients_unused on oauth_clients (created_at) where used_at is null;
create index oauth_flows_client on oauth_flows (client_id);
create index oauth_codes_client on oauth_codes (client_id);
create index oauth_tokens_client on oauth_tokens (client_id);
create index oauth_agent_choices_client on oauth_agent_choices (client_id);
