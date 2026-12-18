package tui

import (
	"github.com/hadagaga/FinalHalo/internal/llm"
	"testing"
)

func TestSummaryHidden(t *testing.T) {
	entries := entriesFromHistory([]HistoryMessage{{Role: "user", Name: llm.SummaryName, Content: "note"}, {Role: "user", Content: "note"}})
	if len(entries) != 1 || entries[0].kind != entryUser {
		t.Fatal(entries)
	}
}
