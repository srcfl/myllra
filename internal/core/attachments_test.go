package core

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
)

// A file name keeps its last path segment, loses what could hide or turn its text around, and is
// cut to MaxAttachmentNameChars characters with its extension kept.
func TestAttachmentNamesAreCleanedAndCut(t *testing.T) {
	for raw, want := range map[string]string{
		"report.pdf":                    "report.pdf",
		"../../etc/passwd":              "passwd",
		`C:\Users\alice\contract.docx`:  "contract.docx",
		"  notes.txt  ":                 "notes.txt",
		"inv\u202eoice.pdf":             "invoice.pdf",
		"bell\x07.txt":                  "bell.txt",
		"tab\there.md":                  "tabhere.md",
		"zero\u200bwidth.csv":           "zerowidth.csv",
		"résumé – final.pdf":            "résumé – final.pdf",
		strings.Repeat("a", 300) + ".x": strings.Repeat("a", api.MaxAttachmentNameChars-2) + ".x",
		strings.Repeat("é", 250):        strings.Repeat("é", api.MaxAttachmentNameChars),
	} {
		got, err := AttachmentName(raw)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", raw, got, err, want)
		}
		if n := len([]rune(got)); n > api.MaxAttachmentNameChars {
			t.Errorf("%q: %d characters", raw, n)
		}
	}
	for _, raw := range []string{"", "   ", "dir/", "..", "a/..", "\x00\x01", "bad\xffutf8"} {
		if got, err := AttachmentName(raw); !isInvalid(err) {
			t.Errorf("%q: got %q, %v; want invalid", raw, got, err)
		}
	}
}

func isInvalid(err error) bool {
	var e *apierr.Error
	return errors.As(err, &e) && e.Code == api.CodeInvalid
}

// A file keeps the type the server sniffs when it is one a browser shows safely; anything else,
// HTML and SVG among them, is application/octet-stream. The type a client names plays no part.
func TestAttachmentTypesAreSniffedAndAllowListed(t *testing.T) {
	for body, want := range map[string]string{
		"plain words\n":                                "text/plain; charset=utf-8",
		"name,amount\nalice,3\n":                       "text/plain; charset=utf-8",
		"%PDF-1.7\n":                                   "application/pdf",
		"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR":          "image/png",
		"\xff\xd8\xff\xe0":                             "image/jpeg",
		"PK\x03\x04rest":                               "application/zip",
		"<!DOCTYPE html><script>alert(1)</script>":     "application/octet-stream",
		"<html><body>hi</body></html>":                 "application/octet-stream",
		"<?xml version=\"1.0\"?><svg onload=\"x()\"/>": "application/octet-stream",
		"<svg xmlns=\"http://www.w3.org/2000/svg\"/>":  "application/octet-stream",
		"\x00\x01\x02\x03binary":                       "application/octet-stream",
		"\x00asm\x01\x00\x00\x00":                      "application/octet-stream",
		"  <div onclick=\"x()\">hi</div>":              "application/octet-stream",
		"\ufeff<svg/>":                                 "application/octet-stream",
		"a < b, and b > c\n":                           "text/plain; charset=utf-8",
	} {
		if got := AttachmentType([]byte(body)); got != want {
			t.Errorf("%q: got %s, want %s", body, got, want)
		}
	}
}

// Programs are refused: ELF, Windows PE and Mach-O, thin or fat. What only looks a little like
// one is not.
func TestProgramsAreKnownByTheirHeaders(t *testing.T) {
	pe := make([]byte, 0x80)
	copy(pe, "MZ")
	binary.LittleEndian.PutUint32(pe[0x3c:], 0x40)
	copy(pe[0x40:], "PE\x00\x00")
	fat := []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 2}
	class := []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 52}
	for name, c := range map[string]struct {
		body []byte
		want string
	}{
		"elf":           {[]byte("\x7fELF\x02\x01\x01"), "an ELF program"},
		"pe":            {pe, "a Windows program"},
		"macho64":       {[]byte{0xcf, 0xfa, 0xed, 0xfe, 7, 0, 0, 1}, "a Mach-O program"},
		"macho32be":     {[]byte{0xfe, 0xed, 0xfa, 0xce, 0, 0, 0, 7}, "a Mach-O program"},
		"fat":           {fat, "a Mach-O program"},
		"java class":    {class, ""},
		"mz text":       {[]byte("MZ is how this note starts, and it is long enough to have an offset in it..."), ""},
		"mz short":      {[]byte("MZ"), ""},
		"plain":         {[]byte("ELF is a word"), ""},
		"pe past end":   {append(append([]byte(nil), pe[:0x40]...), 'P'), ""},
		"empty":         {nil, ""},
		"script":        {[]byte("#!/bin/sh\necho hi\n"), ""},
		"short macho":   {[]byte{0xcf, 0xfa, 0xed}, ""},
		"zip not macho": {[]byte("PK\x03\x04\x00\x00\x00\x00"), ""},
	} {
		if got := executableKind(c.body); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestExpectedSHA256IsSixtyFourHexDigits(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for raw, want := range map[string]string{sum: sum, strings.ToUpper(sum): sum, " " + sum + "\n": sum} {
		if got, err := sha256Hex(raw); err != nil || got != want {
			t.Errorf("%q: %q, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "abc", strings.Repeat("g", 64), sum + "00"} {
		if _, err := sha256Hex(raw); !isInvalid(err) {
			t.Errorf("%q: %v", raw, err)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1 KiB", 1536: "1.5 KiB", 10 << 20: "10 MiB",
		500 << 20: "500 MiB", 3 << 30: "3 GiB", 46080: "45 KiB",
	} {
		if got := HumanBytes(n); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
}
