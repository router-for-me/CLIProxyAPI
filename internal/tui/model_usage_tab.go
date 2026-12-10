package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelusage"
)

// modelUsageTabModel shows usage merged per user-defined model group
// (for example Claude Opus 5.5 served by Kiro, Claude Code and Devin).
type modelUsageTabModel struct {
	client   *Client
	viewport viewport.Model
	snap     modelusage.Snapshot
	err      error
	status   string
	width    int
	height   int
	ready    bool
	cursor   int

	// Adding happens in two steps: the group name, then optional model patterns.
	adding      bool
	addingName  string
	input       textinput.Model
	confirmName string
}

type modelUsageDataMsg struct {
	snap modelusage.Snapshot
	err  error
}

type modelUsageActionMsg struct {
	action string
	err    error
}

func newModelUsageTabModel(client *Client) modelUsageTabModel {
	ti := textinput.New()
	ti.CharLimit = 512
	return modelUsageTabModel{client: client, input: ti}
}

func (m modelUsageTabModel) Init() tea.Cmd { return m.fetch }

func (m modelUsageTabModel) fetch() tea.Msg {
	snap, err := m.client.GetModelUsage()
	return modelUsageDataMsg{snap: snap, err: err}
}

// capturingInput reports whether keystrokes must go to the text input
// instead of the global shortcuts.
func (m modelUsageTabModel) capturingInput() bool { return m.adding }

func (m modelUsageTabModel) Update(msg tea.Msg) (modelUsageTabModel, tea.Cmd) {
	switch msg := msg.(type) {
	case localeChangedMsg:
		m.refreshView()
		return m, nil
	case modelUsageDataMsg:
		m.err = msg.err
		if msg.err == nil {
			m.snap = msg.snap
			if m.cursor >= len(m.snap.Groups) {
				m.cursor = max(0, len(m.snap.Groups)-1)
			}
		}
		m.refreshView()
		return m, nil
	case modelUsageActionMsg:
		if msg.err != nil {
			m.status = errorStyle.Render("✗ " + msg.err.Error())
		} else {
			m.status = successStyle.Render("✓ " + msg.action)
		}
		m.refreshView()
		return m, m.fetch
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	if m.adding {
		// Paste and cursor blink arrive as non-key messages.
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.refreshView()
		return m, cmd
	}
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return m, cmd
}

func (m modelUsageTabModel) handleKey(msg tea.KeyMsg) (modelUsageTabModel, tea.Cmd) {
	if m.adding {
		switch msg.String() {
		case "enter":
			value := strings.TrimSpace(m.input.Value())
			if m.addingName == "" {
				if value == "" {
					m.stopAdding()
					return m, nil
				}
				m.addingName = value
				m.input.SetValue("")
				m.input.Prompt = T("model_usage_patterns_prompt")
				m.refreshView()
				return m, textinput.Blink
			}
			group := modelusage.Group{Name: m.addingName, Models: splitPatterns(value)}
			m.stopAdding()
			return m, func() tea.Msg {
				if err := m.client.AddModelUsageGroup(group); err != nil {
					return modelUsageActionMsg{err: err}
				}
				return modelUsageActionMsg{action: T("model_usage_added")}
			}
		case "esc":
			m.stopAdding()
			return m, nil
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.refreshView()
			return m, cmd
		}
	}

	if m.confirmName != "" {
		name := m.confirmName
		m.confirmName = ""
		if msg.String() == "y" || msg.String() == "Y" {
			return m, func() tea.Msg {
				if err := m.client.DeleteModelUsageGroup(name); err != nil {
					return modelUsageActionMsg{err: err}
				}
				return modelUsageActionMsg{action: T("model_usage_deleted")}
			}
		}
		m.refreshView()
		return m, nil
	}

	switch msg.String() {
	case "j", "down":
		if n := len(m.snap.Groups); n > 0 {
			m.cursor = (m.cursor + 1) % n
			m.refreshView()
		}
		return m, nil
	case "k", "up":
		if n := len(m.snap.Groups); n > 0 {
			m.cursor = (m.cursor - 1 + n) % n
			m.refreshView()
		}
		return m, nil
	case "a":
		m.adding = true
		m.addingName = ""
		m.input.SetValue("")
		m.input.Prompt = T("model_usage_name_prompt")
		m.input.Focus()
		m.refreshView()
		return m, textinput.Blink
	case "d":
		if m.cursor < len(m.snap.Groups) {
			m.confirmName = m.snap.Groups[m.cursor].Name
			m.refreshView()
		}
		return m, nil
	case "r":
		m.status = ""
		return m, m.fetch
	}
	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	return m, cmd
}

func (m *modelUsageTabModel) stopAdding() {
	m.adding = false
	m.addingName = ""
	m.input.Blur()
	m.refreshView()
}

func splitPatterns(value string) []string {
	var out []string
	for _, p := range strings.Split(value, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (m *modelUsageTabModel) SetSize(w, h int) {
	m.width = w
	m.height = h
	if !m.ready {
		m.viewport = viewport.New(w, h)
		m.ready = true
	} else {
		m.viewport.Width = w
		m.viewport.Height = h
	}
	m.viewport.SetContent(m.renderContent())
}

func (m *modelUsageTabModel) refreshView() {
	if m.ready {
		m.viewport.SetContent(m.renderContent())
	}
}

func (m modelUsageTabModel) View() string {
	if !m.ready {
		return T("loading")
	}
	return m.viewport.View()
}

func (m modelUsageTabModel) renderContent() string {
	var sb strings.Builder
	sb.WriteString(titleStyle.Render(T("model_usage_title")))
	sb.WriteString("\n")
	sb.WriteString(helpStyle.Render(T("model_usage_help")))
	sb.WriteString("\n\n")

	if m.adding {
		if m.addingName != "" {
			sb.WriteString(labelStyle.UnsetWidth().Render(T("model_usage_name_prompt") + m.addingName))
			sb.WriteString("\n")
		}
		sb.WriteString(m.input.View())
		sb.WriteString("\n")
		sb.WriteString(helpStyle.Render(T("model_usage_patterns_hint")))
		sb.WriteString("\n\n")
	}
	if m.confirmName != "" {
		sb.WriteString(warningStyle.Render(fmt.Sprintf(T("model_usage_confirm_delete"), m.confirmName)))
		sb.WriteString("\n\n")
	}
	if m.status != "" {
		sb.WriteString(m.status)
		sb.WriteString("\n\n")
	}
	if m.err != nil {
		sb.WriteString(errorStyle.Render("⚠ " + m.err.Error()))
		sb.WriteString("\n")
		return sb.String()
	}

	if len(m.snap.Groups) == 0 {
		sb.WriteString(subtitleStyle.Render(T("model_usage_empty")))
		sb.WriteString("\n\n")
	}
	header := fmt.Sprintf("  %-40s %9s %7s %12s %12s %12s %12s", T("model_usage_col_source"), T("model_usage_col_requests"), T("model_usage_col_failed"), T("model_usage_col_input"), T("model_usage_col_output"), T("model_usage_col_cached"), T("model_usage_col_total"))
	for i, g := range m.snap.Groups {
		marker := "  "
		if i == m.cursor {
			marker = "▸ "
		}
		sb.WriteString(labelStyle.UnsetWidth().Render(marker + g.Name))
		sb.WriteString(helpStyle.Render("  [" + strings.Join(g.Patterns, ", ") + "]"))
		sb.WriteString("\n")
		sb.WriteString(tableHeaderStyle.Render(header))
		sb.WriteString("\n")
		for _, p := range g.Providers {
			sb.WriteString(usageRow(providerLabel(p.Provider), p.Totals))
			sb.WriteString(helpStyle.Render("      " + strings.Join(p.Models, ", ")))
			sb.WriteString("\n")
		}
		sb.WriteString(valueStyle.Render(usageRow(T("model_usage_merged"), g.Total)))
		sb.WriteString("\n")
	}

	if len(m.snap.Models) > 0 {
		sb.WriteString(labelStyle.UnsetWidth().Render(T("model_usage_seen")))
		sb.WriteString("\n")
		sb.WriteString(tableHeaderStyle.Render(header))
		sb.WriteString("\n")
		for _, mt := range m.snap.Models {
			sb.WriteString(usageRow(providerLabel(mt.Provider)+" · "+mt.Model, mt.Totals))
		}
	}
	return sb.String()
}

// providerLabel names providers the way users think of them.
func providerLabel(provider string) string {
	if provider == "claude" {
		return "claude (Claude Code)"
	}
	return provider
}

func usageRow(label string, t modelusage.Totals) string {
	if len([]rune(label)) > 40 {
		label = string([]rune(label)[:39]) + "…"
	}
	return fmt.Sprintf("  %-40s %9d %7d %12d %12d %12d %12d\n", label, t.Requests, t.Failed, t.InputTokens, t.OutputTokens, t.CachedTokens, t.TotalTokens)
}
