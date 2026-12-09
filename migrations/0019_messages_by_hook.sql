-- A read by author (`GET /api/v1/channels/{channel}/messages?author=`) finds the author first and
-- then reads by index: an agent's messages through messages_agent (0015), a hook's through this
-- one. A hook writes only in its own channel, so its messages are the channel's by that hook.
-- Without it a read by a hook that has written little scans the whole channel. SPEC.md, "Routes".

create index messages_hook on messages (hook_id, id) where hook_id is not null;
