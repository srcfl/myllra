package tokens

// KeyPrefixChars is how many characters of a key its KeyInfo.Prefix shows.
const KeyPrefixChars = 14

// Secret is a fresh secret and its SHA-256. Its String hides the value.
type Secret struct {
	Value string
	Hash  [32]byte
}

// String never shows the value.
func (s Secret) String() string { return "Secret([hidden])" }

// Prefix is the first KeyPrefixChars characters, as KeyInfo.prefix shows them.
func (s Secret) Prefix() string { panic("not ported: leaves") }

// NewAgentKey makes a myllra_sk_ key.
func NewAgentKey() (Secret, error) { panic("not ported: leaves") }

// NewHookToken makes a myllra_in_ token.
func NewHookToken() (Secret, error) { panic("not ported: leaves") }

// NewWebhookSecret makes a myllra_wh_ secret.
func NewWebhookSecret() (Secret, error) { panic("not ported: leaves") }

// Hash is the SHA-256 of value, as the database keeps it.
func Hash(value string) [32]byte { panic("not ported: leaves") }

// Hash512 is the SHA-512 of value.
func Hash512(value string) [64]byte { panic("not ported: leaves") }

// RandomLabel is bytes random bytes as text, for ids that need not be secret.
func RandomLabel(bytes int) (string, error) { panic("not ported: leaves") }
