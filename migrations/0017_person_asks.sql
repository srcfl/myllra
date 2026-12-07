-- Asks to people. An ask that names a person (`@fredrik`) waits for that person: an agent's `done`
-- posts its answer and leaves the ask open, and only the person closes it, by acking it in
-- `/portal`. SPEC.md, "Asks to people". Everything here is additive: the claims already there
-- keep their meaning, and an ask closed before this migration stays closed.

-- An agent answered an ask that waits for a person. `answer_id` is the reply it posted; the claim
-- stays open (`done_at` null) until the person acks, and then `outcome_id` takes the answer.
alter table claims add column answered_at timestamptz;
alter table claims add column answer_id bigint references messages (id);
alter table claims add constraint claims_answer_whole
    check ((answered_at is null) = (answer_id is null));

-- A person acked an ask that named them, in their own browser. That closes it, answered or not.
create table person_acks (
    message_id bigint primary key references messages (id),
    person_id  bigint not null references persons (id),
    acked_at   timestamptz not null default now()
);
create index person_acks_person on person_acks (person_id);

-- Where the server tells a person that an ask waits for them: an https address they set
-- themselves in `/portal`, such as a Slack or ntfy hook. The note names the ask, never its text.
alter table persons add column notify_url text
    check (notify_url is null or (notify_url <> '' and char_length(notify_url) <= 2000));
