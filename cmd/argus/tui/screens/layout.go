package screens

import (
	"strings"

	"github.com/argusxdr/argus/cmd/argus/tui/components"
	"github.com/argusxdr/argus/cmd/argus/tui/theme"
	"github.com/charmbracelet/lipgloss"
)

// chrome is the number of lines that the application puts around a screen: its title,
// the global keys and the status bar.
const chrome = 3

// fitTable gives a table the lines that the window has left between what is above and
// below it. If a screen is too high, its first lines are the ones that disappear.
func fitTable(t *components.Table, windowHeight int, above, below string) {
	if windowHeight == 0 {
		return // not known yet
	}
	const border = 2
	t.SetHeight(max(windowHeight-chrome-border-strings.Count(above, "\n")-strings.Count(below, "\n")-1, 4))
}

// wrap breaks lines that are wider than the screen, where their end would be cut off.
func wrap(text string, width int) string {
	if width <= 0 {
		return text
	}
	var b strings.Builder
	column := 0
	for _, r := range text {
		w := lipgloss.Width(string(r))
		switch {
		case r == '\n':
			column = 0
		case column > 0 && column+w > width:
			b.WriteByte('\n')
			column = w
		default:
			column += w
		}
		b.WriteRune(r)
	}
	return b.String()
}

// errorText shows an error in a panel, all of it.
func errorText(err string, windowWidth int) string {
	return theme.ErrorText.Render(wrap("Error: "+err, windowWidth-4))
}

// statusText shows the result of an action on lines of its own, or nothing.
func statusText(status string, windowWidth int) string {
	if status == "" {
		return ""
	}
	return theme.Subtle.Render(wrap(status, windowWidth)) + "\n"
}
