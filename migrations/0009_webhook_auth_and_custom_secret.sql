-- Allow caller-supplied webhook secrets (e.g. Grok Bot / GitHub HMAC secrets)
-- and optional encrypted Authorization headers on outgoing webhooks.
alter table webhooks drop constraint webhooks_secret_check;
alter table webhooks add constraint webhooks_secret_check check (secret <> '');
alter table webhooks add column auth_header text check (auth_header is null or auth_header <> '');
