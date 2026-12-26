// Keymap (Phase 4 consolidated):
//
// Cross-screen contract: Enter=open, Esc=back, /=filter, r=refresh, ?=help (global), q=quit (global)
//
// Local bindings:
//   enter    — scroll the text of the selected rule (compliant: enter=open)
//   esc      — back to the list (compliant: esc=back)
//   e        — open selected rule in $EDITOR [DEVIATION: screen-specific, no contract conflict]
//   t        — toggle rule enabled/disabled [DEVIATION: screen-specific, no contract conflict]
//   r        — refresh rule list (compliant: r=refresh)

package screens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	"github.com/argusxdr/argus/cmd/argus/tui/components"
	"github.com/argusxdr/argus/cmd/argus/tui/theme"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// RulesLoadedMsg carries the list of detection rules.
type RulesLoadedMsg struct {
	Rules []api.Rule
	Err   error
}

// RuleSelectedMsg carries the full YAML for the selected rule.
type RuleSelectedMsg struct {
	Rule api.Rule
	Err  error
}

// RuleUpdatedMsg is returned after an $EDITOR session completes.
type RuleUpdatedMsg struct {
	RuleID    string
	NewYAML   string
	Unchanged bool // nothing was sent to the server
	Err       error
	draft     *ruleDraft // with Err: what the user has written
}

// RuleToggleResultMsg is returned after toggling a rule's enabled state.
type RuleToggleResultMsg struct {
	RuleID  string
	Enabled bool
	Err     error
}

// rulesPane identifies which pane has keyboard focus.
type rulesPane int

const (
	rulesPaneList    rulesPane = iota
	rulesPanePreview           // YAML viewport on right
)

// rulesConfirmAction identifies a pending destructive action.
type rulesConfirmAction int

const (
	rulesConfirmNone   rulesConfirmAction = iota
	rulesConfirmToggle                    // enable/disable toggle
)

// ruleColumns returns the columns for a window, in which the text needs a place too.
func ruleColumns(windowWidth int) []table.Column {
	return []table.Column{
		{Title: "NAME", Width: max(12, min(windowWidth-59, 28))},
		{Title: "SEV", Width: 7},
		{Title: "STATUS", Width: 10},
	}
}

// RulesModel is the Bubbletea model for the Detection Rules screen.
//
// The list is on the left. On the right is the text of the rule that is highlighted in
// it, which is the one that keys apply to.
type RulesModel struct {
	apiClient     *api.Client
	rules         []api.Rule
	selectedRule  *api.Rule
	table         components.Table
	preview       viewport.Model
	activePane    rulesPane
	loading       bool
	spinner       spinner.Model
	err           string
	confirmAction rulesConfirmAction
	confirmModal  components.Modal
	statusMsg     string // brief non-sensitive status ("Rule updated")
	working       bool   // a rule is being edited or toggled
	width, height int    // of the window
	// drafts are texts that could not be saved, by rule. A new session has none
	drafts map[string]ruleDraft
}

// NewRulesModel creates the rules screen.
func NewRulesModel(apiClient *api.Client) RulesModel {
	sp := spinner.New()
	sp.Style = theme.Subtle
	sp.Spinner = spinner.Dot

	m := RulesModel{
		apiClient:  apiClient,
		table:      components.NewTable(ruleColumns(0), nil),
		width:      140,
		height:     40,
		drafts:     map[string]ruleDraft{},
		activePane: rulesPaneList,
		loading:    true,
		spinner:    sp,
	}
	m.layout()
	return m
}

// Init fetches the rule list.
func (m RulesModel) Init() tea.Cmd {
	return tea.Batch(m.fetchRules(), m.spinner.Tick)
}

func (m RulesModel) fetchRules() tea.Cmd {
	if m.apiClient == nil {
		return func() tea.Msg { return RulesLoadedMsg{} }
	}
	client := m.apiClient
	return func() tea.Msg {
		var resp struct {
			Rules []api.Rule `json:"rules"`
		}
		if err := client.Get(context.Background(), "/api/v1/rules", &resp); err != nil {
			return RulesLoadedMsg{Err: err}
		}
		return RulesLoadedMsg{Rules: resp.Rules}
	}
}

func (m RulesModel) toggleRule(rule api.Rule) tea.Cmd {
	if m.apiClient == nil {
		return func() tea.Msg {
			return RuleToggleResultMsg{RuleID: rule.ID, Enabled: !rule.Enabled}
		}
	}
	client := m.apiClient
	newEnabled := !rule.Enabled
	ruleID := rule.ID
	return func() tea.Msg {
		if err := setEnabled(context.Background(), client, ruleID, newEnabled); err != nil {
			return RuleToggleResultMsg{RuleID: ruleID, Err: err}
		}
		return RuleToggleResultMsg{RuleID: ruleID, Enabled: newEnabled}
	}
}

// setEnabled changes one field of a rule. The server replaces the rule by what it is
// sent, so all the others have to go with it, as they are now.
func setEnabled(ctx context.Context, client *api.Client, ruleID string, enabled bool) error {
	path := rulePath(ruleID)
	var rule map[string]json.RawMessage
	if err := client.Get(ctx, path, &rule); err != nil {
		return err
	}
	if rule == nil {
		return errors.New("the server has no definition of this rule")
	}
	rule["enabled"] = json.RawMessage(strconv.FormatBool(enabled))
	return client.Put(ctx, path, rule, nil)
}

// CapturesKeys reports whether a question waits for a key.
func (m RulesModel) CapturesKeys() bool { return m.confirmAction != rulesConfirmNone }

// Update implements tea.Model.
func (m RulesModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	updated, cmd := m.UpdateRules(msg)
	return updated, cmd
}

// UpdateRules is the type-safe update method.
func (m RulesModel) UpdateRules(msg tea.Msg) (RulesModel, tea.Cmd) {
	m, cmd := m.update(msg)
	m.layout()
	return m, cmd
}

func (m RulesModel) update(msg tea.Msg) (RulesModel, tea.Cmd) {
	switch msg := msg.(type) {
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case RulesLoadedMsg:
		m.loading = false
		if msg.Err != nil {
			m.err = msg.Err.Error()
			return m, nil
		}
		m.err = ""
		m.rules = msg.Rules
		m.table.SetRows(m.buildRows())
		before := ""
		if m.selectedRule != nil {
			before = m.selectedRule.ID
			if i := slices.IndexFunc(m.rules, func(r api.Rule) bool { return r.ID == before }); i >= 0 {
				m.table.SetCursor(i)
			}
		}
		m.selectedRule = nil
		m.follow()
		if m.selectedRule == nil || m.selectedRule.ID != before {
			m.confirmAction = rulesConfirmNone // it was about another
		}
		return m, nil

	case ruleEditedMsg:
		m.statusMsg = "Saving…"
		return m, saveRule(m.apiClient, msg)

	case RuleUpdatedMsg:
		m.working = false
		_, kept := m.drafts[msg.RuleID]
		switch {
		case msg.Err != nil:
			m.statusMsg = "Edit failed: " + msg.Err.Error()
			if msg.draft != nil {
				m.drafts[msg.RuleID] = *msg.draft
				kept = true
			}
			if kept {
				m.statusMsg += ". Your text is kept: [e] opens it. Save it there to try again, or close it without saving to drop it"
			}
			if errors.Is(msg.Err, errRuleChanged) {
				return m, m.fetchRules()
			}
			return m, nil
		case msg.Unchanged:
			delete(m.drafts, msg.RuleID)
			m.statusMsg = "The rule was not changed"
			if kept {
				m.statusMsg += ", and your text was dropped"
			}
			return m, nil
		}
		delete(m.drafts, msg.RuleID)
		m.statusMsg = "Rule updated"
		for i, r := range m.rules {
			if r.ID == msg.RuleID && msg.NewYAML != "" {
				m.rules[i].YAML = msg.NewYAML
			}
		}
		return m, m.fetchRules() // its name and state can have changed

	case RuleToggleResultMsg:
		m.working = false
		if msg.Err != nil {
			m.statusMsg = "Toggle failed: " + msg.Err.Error()
			return m, nil
		}
		for i, r := range m.rules {
			if r.ID == msg.RuleID {
				m.rules[i].Enabled = msg.Enabled
			}
		}
		m.table.SetRows(m.buildRows())
		m.statusMsg = "Rule toggled"
		return m, m.fetchRules() // the text of the rule also says it

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m RulesModel) handleKey(msg tea.KeyMsg) (RulesModel, tea.Cmd) {
	// Confirm modal active.
	if m.confirmAction != rulesConfirmNone {
		m.confirmAction = rulesConfirmNone
		if (msg.String() == "y" || msg.String() == "Y") && m.selectedRule != nil {
			m.working = true
			return m, m.toggleRule(*m.selectedRule)
		}
		return m, nil
	}

	switch msg.String() {
	case "enter":
		if m.selectedRule != nil {
			m.activePane = rulesPanePreview
		}
		return m, nil

	case "esc":
		m.activePane = rulesPaneList
		return m, nil

	case "e":
		if m.selectedRule != nil && !m.working {
			m.working = true
			m.statusMsg = "Opening the editor…"
			var kept *ruleDraft
			if draft, ok := m.drafts[m.selectedRule.ID]; ok {
				kept = &draft
				m.statusMsg = "Opening your text that was not saved…"
			}
			return m, openRule(m.apiClient, m.selectedRule.ID, kept)
		}
		return m, nil

	case "t":
		if m.selectedRule != nil && !m.working {
			statusLabel := "disable"
			if !m.selectedRule.Enabled {
				statusLabel = "enable"
			}
			m.confirmAction = rulesConfirmToggle
			m.confirmModal = components.NewModal(52, 7, "Toggle Rule",
				fmt.Sprintf("Confirm %s rule %q?\n\n[y] confirm  [any] cancel",
					statusLabel, truncStr(m.selectedRule.Name, 24)))
		}
		return m, nil

	case "r":
		m.loading = true
		m.err = ""
		m.statusMsg = ""
		return m, tea.Batch(m.fetchRules(), m.spinner.Tick)
	}

	// Delegate to active pane.
	var cmd tea.Cmd
	if m.activePane == rulesPanePreview {
		m.preview, cmd = m.preview.Update(msg)
		return m, cmd
	}
	m.table, cmd = m.table.Update(msg)
	m.follow()
	return m, cmd
}

// follow selects the rule that is highlighted in the list. By place, as names need not
// be unique.
func (m *RulesModel) follow() {
	i := m.table.Cursor()
	if i >= len(m.rules) {
		return
	}
	if m.selectedRule == nil || m.selectedRule.ID != m.rules[i].ID {
		m.preview.GotoTop()
	}
	rule := m.rules[i]
	m.selectedRule = &rule
}

// layout shares the window between the list and the text.
func (m *RulesModel) layout() {
	columns := ruleColumns(m.width)
	m.table.SetColumns(columns)
	fitTable(&m.table, m.height, m.top(), m.bottom())
	list := lipgloss.Width(m.table.View())
	m.preview.Width = max(m.width-list-len(rulesGap), 10)
	// As high as the list with its border, less the name of the rule and an empty line
	m.preview.Height = lipgloss.Height(m.table.View()) - 2
	if m.selectedRule != nil {
		m.preview.SetContent(wrap(m.selectedRule.YAML, m.preview.Width))
	}
}

const rulesGap = "  "

func (m RulesModel) buildRows() []table.Row {
	var rows []table.Row
	for _, r := range m.rules {
		status := "disabled"
		if r.Enabled {
			status = "enabled"
		}
		rows = append(rows, table.Row{truncStr(r.Name, 28), fmt.Sprintf("T%d", r.Tier), status})
	}
	return rows
}

// top returns what is above the panes.
func (m RulesModel) top() string {
	header := theme.Emphasis.Render("Detection Rules")
	if len(m.rules) > 0 {
		header += "  " + theme.Muted.Render(fmt.Sprintf("%d rules", len(m.rules)))
	}
	return header + "\n\n"
}

// bottom returns what is below the panes.
func (m RulesModel) bottom() string {
	hints := "[↑↓] select  [enter] scroll text  [e] edit  [t] toggle  [r] refresh  [?] help"
	if m.activePane == rulesPanePreview {
		hints = "[↑↓] scroll text  [esc] list  [e] edit  [t] toggle  [r] refresh  [?] help"
	}
	return statusText(m.statusMsg, m.width) + theme.Muted.Render(hints)
}

// View renders the rules screen.
func (m RulesModel) View() string {
	switch {
	case m.loading:
		return theme.Panel.Render(m.top() + m.spinner.View() + " loading…")
	case m.err != "":
		return theme.Panel.Render(m.top() + statusText(m.statusMsg, m.width-4) +
			errorText(m.err, m.width) + "\n" + theme.Muted.Render("[r] retry"))
	case len(m.rules) == 0:
		return theme.Panel.Render(m.top() + theme.Subtle.Render("No rules found"))
	}

	text := ""
	if m.selectedRule != nil {
		text = theme.Emphasis.Render(truncStr(m.selectedRule.Name, m.preview.Width)) +
			"\n\n" + theme.Code.Render(m.preview.View())
	}
	panes := lipgloss.JoinHorizontal(lipgloss.Top, m.table.View(), rulesGap, text)
	if m.confirmAction != rulesConfirmNone {
		panes = m.confirmModal.Render(panes)
	}
	return m.top() + panes + "\n" + m.bottom()
}

// Title returns the screen name.
func (m RulesModel) Title() string { return "Rules" }

// KeyHelp returns local key bindings for the help overlay.
// Only screen-local bindings are returned; global bindings (q, ?, ctrl+c, esc) are
// rendered from keys/bindings.go and are NOT duplicated here.
func (m RulesModel) KeyHelp() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "scroll the text of the rule")),
		key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back to the list")),
		key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit in $EDITOR")),
		key.NewBinding(key.WithKeys("t"), key.WithHelp("t", "toggle enabled")),
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh rules")),
	}
}
