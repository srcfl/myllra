-- An explicitly configured public MCP client is not an abandoned DCR registration.
alter table oauth_clients add column managed boolean not null default false;
