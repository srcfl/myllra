package rules

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/mentions"
)

// CutMark ends a text that was cut to fit.
const CutMark = "… [cut]"

// The bounds SPEC.md sets. Sizes in characters count Unicode scalar values, as Rust's
// str::chars does; MaxTextBytes (in api) counts bytes.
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
	// MaxSkillsPerSession is how many skills one session may have.
	MaxSkillsPerSession int64 = 20
	// SearchWindow is how many messages a read with query looks through at most.
	SearchWindow int64 = 5000
)

// invalid is the 400 every check here answers. It returns error, not *apierr.Error, so that a
// check's nil can never turn into a non-nil interface on the way out.
func invalid(format string, args ...any) error {
	return apierr.Invalid(fmt.Sprintf(format, args...))
}

// NoNul refuses a value that holds a NUL character (U+0000). Postgres keeps none in text, so a
// string that holds one would fail in the database; every string that reaches it passes here
// first and is refused with 400 instead. field names the value in the error.
func NoNul(value, field string) error {
	if strings.IndexByte(value, 0) >= 0 {
		return invalid("%s holds a NUL character (U+0000); take it out and send again.", field)
	}
	return nil
}

// ReplaceNul turns every NUL into U+FFFD: what a hook post's text gets, since an alarm must not
// be lost.
func ReplaceNul(text string) string {
	return strings.ReplaceAll(text, "\x00", "�")
}

// Text checks a message's text: 1 byte to 16 KiB of UTF-8, whitespace and all, with no NUL.
func Text(text string) error {
	if err := NoNul(text, "The text"); err != nil {
		return err
	}
	if text == "" {
		return invalid("The text is empty; send 1 byte to 16 KiB of text.")
	}
	if len(text) > api.MaxTextBytes {
		return invalid("The text is %d bytes; send at most %d.", len(text), api.MaxTextBytes)
	}
	return nil
}

// Cut shortens a text that is too long at a character boundary so that, with CutMark on the end,
// it fits in 16 KiB. A text that fits comes back as it is.
func Cut(text string) string {
	if len(text) <= api.MaxTextBytes {
		return text
	}
	end := api.MaxTextBytes - len(CutMark)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + CutMark
}

// ClientID checks a post's client_id: 1 to 100 characters, no NUL. nil stays nil.
func ClientID(id *string) (*string, error) {
	return optionalLabel(id, "client_id", MaxClientIDChars)
}

// HookSeconds checks a time a hook is given to post within, expect_every or a pulse's next: 60
// to 604800 seconds. nil is fine: none was given.
func HookSeconds(seconds *uint32, field string) error {
	if seconds != nil && (*seconds < api.MinHookExpectSeconds || *seconds > api.MaxHookExpectSeconds) {
		return invalid("%s must be %d to %d seconds.", field, api.MinHookExpectSeconds, api.MaxHookExpectSeconds)
	}
	return nil
}

// HookNext reads a pulse's next, the seconds within which the hook posts again: a whole number,
// 60 to 604800. nil stays nil.
func HookNext(raw *string) (*uint32, error) {
	if raw == nil {
		return nil, nil
	}
	// ParseUint takes digits alone: no sign, no space, no fraction.
	n, err := strconv.ParseUint(*raw, 10, 32)
	if err != nil {
		return nil, invalid("next must be %d to %d seconds.", api.MinHookExpectSeconds, api.MaxHookExpectSeconds)
	}
	seconds := uint32(n)
	if err := HookSeconds(&seconds, "next"); err != nil {
		return nil, err
	}
	return &seconds, nil
}

// HookKey checks a hook post's key: 1 to 200 characters, no NUL. nil stays nil.
func HookKey(key *string) (*string, error) {
	return optionalLabel(key, "key", MaxHookKeyChars)
}

func optionalLabel(value *string, field string, max int) (*string, error) {
	if value == nil {
		return nil, nil
	}
	if *value == "" || utf8.RuneCountInString(*value) > max {
		return nil, invalid("%s must be 1 to %d characters.", field, max)
	}
	if err := NoNul(*value, field); err != nil {
		return nil, err
	}
	return value, nil
}

// Session checks the session label from the Myllra-Session header. Missing, empty or only
// whitespace is api.DefaultSession; otherwise the label is trimmed and must be 1 to 100
// characters with no control characters (NUL is one).
//
// strings.TrimSpace and unicode.IsControl agree with Rust's str::trim and char::is_control on
// every char; the tests check that.
func Session(header *string) (string, error) {
	var label string
	if header != nil {
		label = strings.TrimSpace(*header)
	}
	if label == "" {
		return api.DefaultSession, nil
	}
	if utf8.RuneCountInString(label) > api.MaxSessionChars || strings.ContainsFunc(label, unicode.IsControl) {
		return "", invalid("The Myllra-Session header must be 1 to %d characters with no control characters.",
			api.MaxSessionChars)
	}
	return label, nil
}

// ClaimSeconds checks a claim's life in seconds: 60 to 86400, 1800 when nil.
func ClaimSeconds(ttl *uint32) (uint32, error) {
	value := valueOr(ttl, api.DefaultClaimSeconds)
	if value < api.MinClaimSeconds || value > api.MaxClaimSeconds {
		return 0, invalid("ttl_seconds must be %d to %d.", api.MinClaimSeconds, api.MaxClaimSeconds)
	}
	return value, nil
}

// ReadLimit checks how many messages read returns: 1 to 200, 50 when nil.
func ReadLimit(limit *uint32) (uint32, error) {
	return bounded(limit, DefaultReadLimit, MaxReadLimit, "limit")
}

// WaitLimit checks how many messages wait returns: 1 to 100, 20 when nil.
func WaitLimit(limit *uint32) (uint32, error) {
	return bounded(limit, DefaultWaitLimit, MaxWaitLimit, "limit")
}

// WaitSeconds checks how long wait holds: 0 to 25 seconds, 25 when nil.
func WaitSeconds(timeout *uint64) (uint64, error) {
	value := valueOr(timeout, api.MaxWaitSeconds)
	if value > api.MaxWaitSeconds {
		return 0, invalid("timeout must be 0 to %d seconds.", api.MaxWaitSeconds)
	}
	return value, nil
}

func bounded(limit *uint32, def, max uint32, name string) (uint32, error) {
	value := valueOr(limit, def)
	if value == 0 || value > max {
		return 0, invalid("%s must be 1 to %d.", name, max)
	}
	return value, nil
}

func valueOr[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

// ReservedChannelNames are the names no new team channel gets: each reads as a command or as no
// value at all, so a channel of that name is most likely a call that meant something else, such
// as the MCP tool channel sent {"name": "list"} to list the channels (srcfl/myllra#19). A
// channel made with one of them before they were kept back keeps its name, and can be removed
// ("Removing a channel"). SPEC.md, Routes, POST /api/v1/channels.
var ReservedChannelNames = []string{
	"list", "ls", "help", "create", "new", "add", "delete", "remove", "rm", "archive", "all",
	"channel", "channels", "none", "null", "undefined",
}

// TeamChannelName checks a new team channel's name: lower-case letters, digits and hyphens, 1 to
// 40, starting with a letter or digit, not starting with "own", which is kept for own channels,
// and none of ReservedChannelNames.
func TeamChannelName(name string) error {
	if !mentions.HandleShaped(name, MaxChannelChars) {
		return invalid("A channel name is 1 to %d of a-z, 0-9 and '-', starting with a letter or digit.",
			MaxChannelChars)
	}
	if strings.HasPrefix(name, api.OwnAlias) {
		return invalid(`Channel names that start with "own" are kept for own channels; pick another name.`)
	}
	if slices.Contains(ReservedChannelNames, name) {
		return invalid(`"%s" is kept back as a channel name: it reads as a command, so a channel of that name `+
			`is most likely a mistake. To list the channels, call the MCP tool channel with {"action": "list"} `+
			`(or who), run myllra channels, or GET /api/v1/channels. To make a channel, pick a name that says `+
			`what it is for.`, name)
	}
	return nil
}

// SkillName checks a skill's name. It has the shape of a handle, as in printer or gpu-a100, so
// that @name in a message can reach it.
func SkillName(name string) error {
	if !mentions.IsHandle(name) {
		return invalid(`A skill name is 1 to 32 of a-z, 0-9 and '-', starting with a letter or digit, such as "printer" or "gpu-a100".`)
	}
	return nil
}

// Handle checks a handle for a person, an agent or a hook; what names it in the message.
func Handle(handle, what string) error {
	if !mentions.IsHandle(handle) {
		return invalid("A %s must be 1 to 32 of a-z, 0-9 and '-', starting with a letter or digit.", what)
	}
	return nil
}

// Topic checks a channel's topic: up to 300 characters, no NUL; empty clears the topic.
func Topic(topic string) error {
	return BoundedText(topic, MaxTopicChars, "topic", false)
}

// BoundedText checks free text with an upper bound in characters: no NUL, at most max
// characters, and when required, not empty.
func BoundedText(value string, max int, field string, required bool) error {
	if err := NoNul(value, field); err != nil {
		return err
	}
	if required && value == "" {
		return invalid("%s is empty; send 1 to %d characters.", field, max)
	}
	if utf8.RuneCountInString(value) > max {
		return invalid("%s must be at most %d characters.", field, max)
	}
	return nil
}
