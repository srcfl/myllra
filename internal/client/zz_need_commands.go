package client

// What the commands unit calls and the skeleton has no stub for. The client unit ports these
// from src/cli/config.rs and src/cli/oauth.rs; when it does, this file goes.

// UnnamedKey is the key with no agent's name beside it, from an older login; "" when the file
// has none (FileConfig::unnamed_key).
func (c *FileConfig) UnnamedKey() string { panic("not ported: needed by commands") }

// KeyCount is how many keys the file holds, named or not (FileConfig::key_count).
func (c *FileConfig) KeyCount() int { panic("not ported: needed by commands") }

// Holders is whose keys the file holds, for a message: `fredrik-agy and fredrik-claude`
// (FileConfig::holders).
func (c *FileConfig) Holders() string { panic("not ported: needed by commands") }

// Refresher is the TokenSource of a login that can renew its token: it renews through the
// token endpoint and writes the new pair back into the config file the key came from
// (Client::renewing_from with oauth::refresh_stored). RefreshSource has a field ExpiresAt, so
// it cannot be a TokenSource itself.
func Refresher(src *RefreshSource) TokenSource { panic("not ported: needed by commands") }
