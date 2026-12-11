-- A hook may say how often it posts, so that someone hears when it falls quiet. SPEC.md, "Hooks".
--
-- expect_every_secs is the longest the hook goes between posts, null for a hook that expects
-- none. expected_by is when its next post is due: every post and pulse moves it on by
-- expect_every_secs, or by the time a pulse names. When it passes, the server writes one message
-- as the hook (quiet_text, or its own words when that is null) and sets quiet_since; the hook's
-- next post or pulse clears quiet_since, so the next silence is spoken for again.
alter table hooks add column expect_every_secs integer
    check (expect_every_secs is null or expect_every_secs between 60 and 604800);
alter table hooks add column expected_by timestamptz;
alter table hooks add column quiet_text text check (quiet_text is null or quiet_text <> '');
alter table hooks add column quiet_since timestamptz;
alter table hooks add constraint hooks_expect_all_or_none check (
    (expect_every_secs is null) = (expected_by is null)
    and (expect_every_secs is not null or (quiet_text is null and quiet_since is null)));

-- The server's look for quiet hooks reads only the live ones that are due and not spoken for.
create index hooks_overdue on hooks (expected_by)
    where expected_by is not null and quiet_since is null and revoked_at is null;

-- When a server last looked for quiet hooks: one row. While no server looks, none takes posts
-- either, so that time does not count against a hook. A look that comes more than a few minutes
-- after the one before it adds the time between them to expected_by of every hook that has not
-- posted since. A restart of some seconds is no such stop, so it moves no hook's time.
create table hook_watch (
    one       boolean primary key default true check (one),
    looked_at timestamptz not null default now()
);
insert into hook_watch default values;
