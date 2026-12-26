package components

import (
	"github.com/argusxdr/argus/cmd/argus/tui/theme"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Table wraps bubbles/table with Argus theme styles.
//
// It keeps the highlighted row in view itself: the inner table, which has only the
// rows that are visible, loses it when the rows, the cursor or the height are set.
type Table struct {
	inner  table.Model
	rows   []table.Row
	cursor int
	first  int // index of the first visible row
}

// NewTable creates a themed table with the given columns and rows.
func NewTable(columns []table.Column, rows []table.Row) Table {
	t := table.New(
		table.WithColumns(columns),
		table.WithFocused(true),
		table.WithHeight(20),
	)

	s := table.DefaultStyles()
	s.Header = lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color(theme.ColorText)).
		Background(lipgloss.Color(theme.ColorBorder)).
		BorderStyle(lipgloss.NormalBorder()).
		BorderForeground(lipgloss.Color(theme.ColorBorder)).
		BorderBottom(true)
	s.Selected = lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color(theme.ColorBg)).
		Background(lipgloss.Color(theme.ColorAccent))
	t.SetStyles(s)

	result := Table{inner: t}
	result.SetRows(rows)
	return result
}

// SetRows updates the table data. The cursor stays where it is, if it can.
func (t *Table) SetRows(rows []table.Row) {
	t.rows = rows
	t.show()
}

// SetColumns changes the columns.
func (t *Table) SetColumns(columns []table.Column) {
	t.inner.SetColumns(columns)
}

// SetHeight sets the number of lines, with the heading but without the border.
func (t *Table) SetHeight(lines int) {
	t.inner.SetHeight(lines)
	t.show()
}

// show passes the visible rows to the inner table.
func (t *Table) show() {
	height := max(t.inner.Height(), 1)
	t.cursor = max(0, min(t.cursor, len(t.rows)-1))
	t.first = min(t.first, t.cursor, max(0, len(t.rows)-height))
	t.first = max(t.first, t.cursor-height+1)
	t.inner.SetRows(t.rows[t.first:min(t.first+height, len(t.rows))])
	t.inner.SetCursor(t.cursor - t.first)
}

// Update handles key events for the table (navigation).
func (t Table) Update(msg tea.Msg) (Table, tea.Cmd) {
	pressed, ok := msg.(tea.KeyMsg)
	if !ok {
		return t, nil
	}
	page, keys := max(t.inner.Height(), 1), t.inner.KeyMap
	switch {
	case key.Matches(pressed, keys.LineUp):
		t.SetCursor(t.cursor - 1)
	case key.Matches(pressed, keys.LineDown):
		t.SetCursor(t.cursor + 1)
	case key.Matches(pressed, keys.PageUp):
		t.SetCursor(t.cursor - page)
	case key.Matches(pressed, keys.PageDown):
		t.SetCursor(t.cursor + page)
	case key.Matches(pressed, keys.HalfPageUp):
		t.SetCursor(t.cursor - page/2)
	case key.Matches(pressed, keys.HalfPageDown):
		t.SetCursor(t.cursor + page/2)
	case key.Matches(pressed, keys.GotoTop):
		t.SetCursor(0)
	case key.Matches(pressed, keys.GotoBottom):
		t.SetCursor(len(t.rows) - 1)
	}
	return t, nil
}

// View renders the table.
func (t Table) View() string {
	return theme.Panel.Render(t.inner.View())
}

// SelectedRow returns the highlighted row, or nil if there are no rows.
func (t Table) SelectedRow() table.Row {
	if len(t.rows) == 0 {
		return nil
	}
	return t.rows[t.cursor]
}

// Cursor returns the index of the highlighted row.
func (t Table) Cursor() int {
	return t.cursor
}

// SetCursor highlights the row with the index n, or the nearest there is.
func (t *Table) SetCursor(n int) {
	t.cursor = n
	t.show()
}
