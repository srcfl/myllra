-- Only the admin key mint route may insert a gate approval credential.
-- Existing and ordinary keys stay unprivileged, including when their agents are gate reviewers.
alter table agent_keys add column gate_approval boolean not null default false;

create function agent_key_gate_approval_immutable() returns trigger language plpgsql as $$
begin
    if new.gate_approval is distinct from old.gate_approval then
        raise exception 'key gate approval cannot change after creation';
    end if;
    return new;
end $$;

create trigger agent_key_gate_approval_immutable
    before update of gate_approval on agent_keys
    for each row execute function agent_key_gate_approval_immutable();
