package screens

import (
	"os/exec"
	"testing"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRulesModel_InitialState(t *testing.T) {
	m := NewRulesModel(nil)
	assert.True(t, m.loading)
	assert.Equal(t, rulesPaneList, m.activePane)
	assert.Equal(t, rulesConfirmNone, m.confirmAction)
}

func TestRulesModel_RulesLoadedMsg(t *testing.T) {
	m := NewRulesModel(nil)
	rules := []api.Rule{
		{ID: "r1", Name: "rate_spike", Tier: 4, Enabled: true, YAML: "name: rate_spike"},
		{ID: "r2", Name: "drift_l7", Tier: 3, Enabled: false, YAML: "name: drift_l7"},
	}
	updated, _ := m.UpdateRules(RulesLoadedMsg{Rules: rules})
	assert.False(t, updated.loading)
	assert.Len(t, updated.rules, 2)
}

func TestRulesModel_RulesLoadedMsg_Error(t *testing.T) {
	m := NewRulesModel(nil)
	updated, _ := m.UpdateRules(RulesLoadedMsg{Err: assert.AnError})
	assert.False(t, updated.loading)
	assert.NotEmpty(t, updated.err)
}

func TestRulesModel_ToggleKey_ShowsConfirmModal(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	rule := api.Rule{ID: "r1", Name: "rate_spike", Enabled: true}
	m.selectedRule = &rule

	updated, _ := m.UpdateRules(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'t'}})
	assert.Equal(t, rulesConfirmToggle, updated.confirmAction)
}

func TestRulesModel_ToggleConfirm_YConfirms(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	m.confirmAction = rulesConfirmToggle
	rule := api.Rule{ID: "r1", Name: "rate_spike", Enabled: true}
	m.selectedRule = &rule
	m.rules = []api.Rule{rule}

	updated, cmd := m.UpdateRules(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	assert.Equal(t, rulesConfirmNone, updated.confirmAction)
	require.NotNil(t, cmd)
}

func TestRulesModel_ToggleConfirm_OtherKeyCancels(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	m.confirmAction = rulesConfirmToggle
	rule := api.Rule{ID: "r1", Name: "rate_spike", Enabled: true}
	m.selectedRule = &rule

	updated, _ := m.UpdateRules(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	assert.Equal(t, rulesConfirmNone, updated.confirmAction)
}

func TestRulesModel_RuleToggleResult_UpdatesEnabled(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	m.rules = []api.Rule{
		{ID: "r1", Name: "rate_spike", Enabled: true},
	}

	updated, _ := m.UpdateRules(RuleToggleResultMsg{RuleID: "r1", Enabled: false})
	assert.False(t, updated.rules[0].Enabled)
	assert.Equal(t, "Rule toggled", updated.statusMsg)
}

func TestRulesModel_RuleUpdated_UpdatesYAML(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	rule := api.Rule{ID: "r1", Name: "rate_spike", YAML: "old: yaml"}
	m.rules = []api.Rule{rule}
	m.selectedRule = &rule

	updated, _ := m.UpdateRules(RuleUpdatedMsg{RuleID: "r1", NewYAML: "new: yaml"})
	assert.Equal(t, "new: yaml", updated.rules[0].YAML)
	assert.Equal(t, "Rule updated", updated.statusMsg)
}

func TestRulesModel_RefreshKey_SetsLoading(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false

	updated, cmd := m.UpdateRules(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	require.NotNil(t, cmd)
	assert.True(t, updated.loading)
}

func TestRulesModel_View_Loading(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = true
	assert.Contains(t, m.View(), "loading")
}

func TestRulesModel_View_Error(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	m.err = "connection refused"
	assert.Contains(t, m.View(), "connection refused")
}

func TestRulesModel_View_NoRules(t *testing.T) {
	m := NewRulesModel(nil)
	m.loading = false
	assert.Contains(t, m.View(), "No rules")
}

func TestRulesModel_Title(t *testing.T) {
	m := NewRulesModel(nil)
	assert.Equal(t, "Rules", m.Title())
}

func TestRulesModel_KeyHelp_NonEmpty(t *testing.T) {
	m := NewRulesModel(nil)
	assert.NotEmpty(t, m.KeyHelp())
}

// How the editor is run is tested in rules_session_test.go of the package tui.

func TestResolveEditor(t *testing.T) {
	goPath, err := exec.LookPath("go") // is there wherever the tests run
	require.NoError(t, err)
	for editor, want := range map[string][]string{"go": nil, " go ": nil, "go --wait -n": {"--wait", "-n"}} {
		t.Setenv("EDITOR", editor)
		path, args, err := resolveEditor()
		require.NoError(t, err, editor)
		assert.Equal(t, goPath, path, editor)
		assert.ElementsMatch(t, want, args, editor)
	}
	t.Setenv("EDITOR", "no-such-editor")
	_, _, err = resolveEditor()
	assert.ErrorContains(t, err, "$EDITOR")
}

// Ensure RulesModel satisfies tea.Model.
func TestRulesModel_ImplementsTeaModel(t *testing.T) {
	m := NewRulesModel(nil)
	var _ tea.Model = m
}
