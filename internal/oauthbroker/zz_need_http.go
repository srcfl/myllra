package oauthbroker

// AllowedDomains are the Google Workspace domains the broker lets in (Config.AllowedDomains);
// none means any Google account. The start page names them (landing.rs read
// broker.cfg.allowed_domains).
func (b *Broker) AllowedDomains() []string { panic("not ported: needed by http") }
