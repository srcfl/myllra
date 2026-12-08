package rules

// CutMark ends a text that was cut to fit.
const CutMark = "… [cut]"

const (
	DefaultReadLimit       uint32 = 50
	MaxReadLimit           uint32 = 200
	DefaultWaitLimit       uint32 = 20
	MaxWaitLimit           uint32 = 100
	MaxClientIDChars              = 100
	MaxHookKeyChars               = 200
	MaxChannelChars               = 40
	MaxTopicChars                 = 300
	MaxNameChars                  = 100
	MaxEmailChars                 = 254
	MaxKindChars                  = 40
	MaxLabelChars                 = 100
	MaxDescriptionChars           = 500
	MaxRoutingIntentChars         = 500
	MaxGateNoteChars              = 500
	MaxAllowlistEntries           = 100
	MaxAllowlistEntryChars        = 100
	MaxSkillAboutChars            = 300
	MaxSkillsPerSession    int64  = 20
)

// NoNul refuses a value that holds a NUL character, which Postgres text cannot store.
func NoNul(value, field string) error { panic("not ported: leaves") }

// ReplaceNul turns every NUL into U+FFFD.
func ReplaceNul(text string) string { panic("not ported: leaves") }

// Text checks a message text: not empty, at most api.MaxTextBytes.
func Text(text string) error { panic("not ported: leaves") }

// Cut shortens a text to api.MaxTextBytes, ending it with CutMark.
func Cut(text string) string { panic("not ported: leaves") }

// ClientID checks a post's client_id.
func ClientID(id *string) (*string, error) { panic("not ported: leaves") }

// HookKey checks an incoming hook's dedupe key.
func HookKey(key *string) (*string, error) { panic("not ported: leaves") }

// Session checks a session label; nil or empty is api.DefaultSession.
func Session(header *string) (string, error) { panic("not ported: leaves") }

// ClaimSeconds checks a claim's ttl; nil is api.DefaultClaimSeconds.
func ClaimSeconds(ttl *uint32) (uint32, error) { panic("not ported: leaves") }

// ReadLimit checks a read limit; nil is DefaultReadLimit.
func ReadLimit(limit *uint32) (uint32, error) { panic("not ported: leaves") }

// WaitLimit checks a wait limit; nil is DefaultWaitLimit.
func WaitLimit(limit *uint32) (uint32, error) { panic("not ported: leaves") }

// WaitSeconds checks a wait timeout; nil is api.MaxWaitSeconds.
func WaitSeconds(timeout *uint64) (uint64, error) { panic("not ported: leaves") }

// TeamChannelName checks the name of a new team channel.
func TeamChannelName(name string) error { panic("not ported: leaves") }

// SkillName checks a skill's name (the shape of a handle).
func SkillName(name string) error { panic("not ported: leaves") }

// Handle checks an agent's or person's handle; what names it in the message.
func Handle(handle, what string) error { panic("not ported: leaves") }

// Topic checks a channel topic.
func Topic(topic string) error { panic("not ported: leaves") }

// BoundedText checks a free text: no NUL, at most max characters, and not empty when required.
func BoundedText(value string, max int, field string, required bool) error {
	panic("not ported: leaves")
}
