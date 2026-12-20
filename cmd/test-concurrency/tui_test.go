package main

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestTUI_ViewConfig(t *testing.T) {
	m := newModel([]string{"one"})
	var _ tea.Model = m

	loading := m.View()
	if loading.Content != "loading..." || !loading.AltScreen || loading.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("loading view = %+v, want content and terminal modes", loading)
	}

	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	view := m.View()
	if !strings.Contains(view.Content, "one") || !view.AltScreen || view.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("ready view = %+v, want panel and terminal modes", view)
	}
}

func TestTUI_KeyAndMouseNavigation(t *testing.T) {
	m := newModel([]string{"one", "two", "three"})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})

	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if m.focused != 1 {
		t.Fatalf("tab focused %d, want 1", m.focused)
	}

	m.Update(tea.MouseClickMsg{X: 70, Y: 0, Button: tea.MouseLeft})
	if m.focused != 2 {
		t.Fatalf("click focused %d, want 2", m.focused)
	}

	m.Update(tea.MouseClickMsg{X: 99, Y: 23, Button: tea.MouseLeft})
	if m.focused != 2 {
		t.Fatalf("out-of-panel click focused %d, want 2", m.focused)
	}

	m.panels[2].buf.WriteString(strings.Repeat("line\n", 15))
	m.refreshViewport(true)
	m.vp.GotoTop()
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	if m.vp.YOffset() == 0 {
		t.Fatal("wheel did not scroll the focused viewport")
	}
}
