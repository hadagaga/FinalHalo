package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/hadagaga/FinalHalo/internal/config"
)

func TestSetupManual(t *testing.T) {
	s := newSetup(config.Config{}, "/tmp/example/db", "private-pass")
	s.Init()
	s.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	enter := func(value string) {
		s.input.SetValue(value)
		for _, secret := range []string{"private-pass", "private-key"} {
			if strings.Contains(s.View().Content, secret) {
				t.Fatal("secret displayed")
			}
		}
		s.Update(pressKey(tea.KeyEnter))
	}
	enter("invalid")
	if s.index != 0 || s.notice == "" {
		t.Fatal("invalid URL accepted")
	}
	enter("http://localhost:1234/v1")
	enter("demo")
	enter("private-key")
	enter("wrong")
	if s.steps[s.index] != repeatPass || s.notice == "" {
		t.Fatal("confirmation skipped")
	}
	enter("private-pass")
	if !strings.Contains(s.View().Content, "demo") || s.accepted {
		t.Fatal("missing preview")
	}
	s.Update(tea.WindowSizeMsg{Width: 32, Height: 5})
	enter("")
	if s.accepted {
		t.Fatal("hidden confirmation")
	}
	s.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	enter("")
	if !s.accepted || s.draft.LLM.APIKey != "private-key" {
		t.Fatal("installation failed")
	}
}

func TestSetupImport(t *testing.T) {
	d := config.Config{ConfigFile: "/tmp/source/file.toml"}
	d.LLM.BaseURL = "https://example.org/private-path"
	d.LLM.APIKey = "private-key"
	d.Paths.DataDir = "relative"
	s := newSetup(d, "/tmp/example/db", "")
	s.Init()
	s.Update(tea.WindowSizeMsg{Width: 60, Height: 20})
	if s.steps[0] != modelName {
		t.Fatal("prefill ignored")
	}
	s.input.SetValue("demo")
	s.Update(pressKey(tea.KeyEnter))
	if s.steps[s.index] != review || !strings.Contains(s.summary, "/tmp/source/relative") || strings.Contains(s.View().Content, "private-") {
		t.Fatal("bad import preview")
	}
	s.Update(pressKey(tea.KeyEscape))
	if s.input.Value() != "demo" {
		t.Fatal("draft lost")
	}
	_, cmd := s.Update(pressKey(tea.KeyEscape))
	if cmd == nil || s.accepted {
		t.Fatal("cancel failed")
	}
}

func TestSetupUnlock(t *testing.T) {
	s := &setup{steps: []setupStep{unlock}}
	s.Init()
	s.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	s.path = "/tmp/personal.db"
	if body := s.body(); !strings.Contains(body, "输入已有个人库口令") || !strings.Contains(body, s.path) {
		t.Fatal(body)
	}
	s.fresh = true
	if body := s.body(); !strings.Contains(body, "设置新个人库口令") || !strings.Contains(body, s.path) {
		t.Fatal(body)
	}
	s.Update(pressKey(tea.KeyEnter))
	if s.accepted {
		t.Fatal("empty passphrase accepted")
	}
	s.input.SetValue("secret")
	if strings.Contains(s.View().Content, "secret") {
		t.Fatal("unmasked")
	}
	s.Update(pressKey(tea.KeyEnter))
	if !s.accepted || s.pass != "secret" {
		t.Fatal("missing passphrase")
	}
}
