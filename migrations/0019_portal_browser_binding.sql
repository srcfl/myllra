alter table oauth_flows add column browser_binding_hash bytea
    check (browser_binding_hash is null or
           (flow_kind = 'portal' and octet_length(browser_binding_hash) = 32));
