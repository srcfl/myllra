package mcp

import (
	"strings"
	"testing"
)

func TestTheTextsAreTheRustBuilds(t *testing.T) {
	o := loadOracle(t)
	if Note != o.Note {
		t.Errorf("Note:\n got %q\nwant %q", Note, o.Note)
	}
	if InstallLine != o.InstallLine {
		t.Errorf("InstallLine:\n got %q\nwant %q", InstallLine, o.InstallLine)
	}
	if Instructions != o.Instructions {
		got, want := strings.Split(Instructions, "\n"), strings.Split(o.Instructions, "\n")
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				t.Fatalf("Instructions differ at line %d:\n got %q\nwant %q", i+1, got[i], want[i])
			}
		}
		t.Fatalf("Instructions have %d lines, want %d", len(got), len(want))
	}
	if !strings.Contains(Instructions, InstallLine) || !strings.HasSuffix(Instructions, Note) {
		t.Error("the instructions should hold the install line and end with the note")
	}
}
