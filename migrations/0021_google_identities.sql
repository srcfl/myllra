create table google_identities (
    issuer text not null,
    subject text not null check (char_length(subject) between 1 and 255),
    person_id bigint not null unique references persons (id),
    primary key (issuer, subject)
);

create table google_identity_links (
    code_hash bytea primary key check (octet_length(code_hash) = 32),
    issuer text not null,
    subject text not null check (char_length(subject) between 1 and 255),
    person_id bigint not null references persons (id),
    email text not null check (char_length(email) between 1 and 254),
    expires_at timestamptz not null,
    unique (person_id, issuer, subject)
);
create index google_identity_links_expiry on google_identity_links (expires_at);

create index oauth_agent_choices_person on oauth_agent_choices (person_id);
create index oauth_codes_person on oauth_codes (person_id);
