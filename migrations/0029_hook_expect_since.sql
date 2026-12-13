-- A live hook can be told what to expect after it was made (PATCH /api/v1/hooks/{id}). SPEC.md,
-- "Hooks".
--
-- expect_since is when the hook was last told so: its time starts there, as it starts at the
-- hook's own post. Null for a hook that expects what it was made to expect, or nothing. The
-- server's look needs it for the time no server looked (hook_watch): that time is given back to
-- a hook counting from its last post, or from when it was made, and a hook told to expect posts
-- after a restart lost none of it.
alter table hooks add column expect_since timestamptz;
alter table hooks add constraint hooks_expect_since_only_when_expecting check (
    expect_since is null or expect_every_secs is not null);
