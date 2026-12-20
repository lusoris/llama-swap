package main

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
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

func TestTUI_PanelGeometry(t *testing.T) {
	tests := []struct {
		name   string
		width  int
		models []string
	}{
		{name: "two columns", width: 80, models: []string{"one", "two"}},
		{name: "minimum panel width", width: minPanelWidth, models: []string{"one"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newModel(tt.models)
			m.Update(tea.WindowSizeMsg{Width: tt.width, Height: 24})
			for i, p := range m.panels {
				assertPanelGeometry(t, m, i, p)
			}
		})
	}
}

func assertPanelGeometry(t *testing.T, m *model, i int, p *panel) {
	t.Helper()
	p.model = strings.Repeat("x", m.pw-lipgloss.Width("[0] ")-lipgloss.Width(statusWaiting.String())-1)
	panel := m.renderPanel(p, i == m.focused)
	if got, want := lipgloss.Width(panel), m.pw+2; got != want {
		t.Errorf("panel %d width = %d, want %d", i, got, want)
	}
	if got := lipgloss.Height(panel); got != panelHeight {
		t.Errorf("panel %d height = %d, want %d", i, got, panelHeight)
	}
	lines := strings.Split(panel, "\n")
	if len(lines) < 2 || !strings.Contains(lines[1], p.model) || !strings.Contains(lines[1], statusWaiting.String()) {
		t.Errorf("panel %d header wrapped: lines %q", i, lines[:min(3, len(lines))])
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
