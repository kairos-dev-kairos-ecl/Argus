// Keymap (Phase 4 consolidated):
//
// Cross-screen contract: Enter=open, Esc=back, /=filter, r=refresh, ?=help (global), q=quit (global)
//
// Local bindings (compliant with contract):
//
//	/        — open filter
//	enter    — open trace for selected signal
//	p        — pause/resume live stream (screen-specific, no contract conflict)
//	r        — refresh signal list (compliant: r=refresh)
package screens

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/argusxdr/argus/cmd/argus/tui/api"
	"github.com/argusxdr/argus/cmd/argus/tui/components"
	"github.com/argusxdr/argus/cmd/argus/tui/theme"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// --- messages ---

// SignalLoadedMsg carries the initial signal list from the REST API.
type SignalLoadedMsg struct {
	Signals []api.Signal
	Err     error
}

// SignalStreamMsg carries what the live stream has received.
type SignalStreamMsg struct {
	api.StreamBatch
}

// SignalOpenTraceMsg is emitted when the user presses Enter on a signal row.
// The root AppModel handles this by switching to the Trace screen.
type SignalOpenTraceMsg struct {
	TraceID string
}

// maxSignalRows is the upper bound on in-memory signal rows (newest-first).
const maxSignalRows = 1000

// SignalsModel is the Bubbletea model for the Live Signal Feed screen.
//
// Layout:
//
//	┌─ Live Signals ──────────────────── 1,247 signals · live ──────────┐
//	│ TIME      LAYER  SEV   TRACE        APP         CATEGORY          │
//	│ 10:42:13  [L7]   HI    abc123…      qwen-prod   prompt_injection  │
//	└──────────────────────────────────────────────────────────────────┘
//	 [/] filter  [Enter] open trace  [p] pause  [r] refresh  [?] help
type SignalsModel struct {
	apiClient  *api.Client
	stream     *api.Stream // nil without a server
	live       api.StreamStatus
	liveReason string       // why it is not live
	skipped    int          // signals that came too fast to show
	signals    []api.Signal // newest first, capped at maxSignalRows
	shown      []api.Signal // those that match the filter, as in the table
	table      components.Table
	filter     textinput.Model
	filterMode bool
	paused     bool
	loading    bool
	spinner    spinner.Model
	err        string
	width      int
	height     int
}

// signalTableColumns defines the column widths for the signal table.
var signalTableColumns = []table.Column{
	{Title: "TIME", Width: 10},
	{Title: "LAYER", Width: 7},
	{Title: "SEV", Width: 7},
	{Title: "TRACE", Width: 12},
	{Title: "APP", Width: 14},
	{Title: "CATEGORY", Width: 22},
}

// NewSignalsModel creates the signals screen. apiClient may be nil in tests.
func NewSignalsModel(apiClient *api.Client) SignalsModel {
	f := textinput.New()
	f.Placeholder = "filter by app, layer, category…"
	f.CharLimit = 128

	sp := spinner.New()
	sp.Style = theme.Subtle
	sp.Spinner = spinner.Dot

	t := components.NewTable(signalTableColumns, nil)

	return SignalsModel{
		apiClient: apiClient,
		table:     t,
		filter:    f,
		loading:   true,
		spinner:   sp,
	}
}

// Init loads the initial signal list and starts the spinner.
func (m SignalsModel) Init() tea.Cmd {
	return tea.Batch(
		m.fetchSignals(),
		m.spinner.Tick,
	)
}

// fetchSignals issues a GET /v1/signals?limit=100 returning a SignalLoadedMsg.
// The route is /v1/signals (no /api prefix) and returns QueryResponse{signals:[...],total_hint:N}.
func (m SignalsModel) fetchSignals() tea.Cmd {
	if m.apiClient == nil {
		return func() tea.Msg {
			return SignalLoadedMsg{Signals: nil}
		}
	}
	client := m.apiClient
	return func() tea.Msg {
		var resp struct {
			Signals []api.Signal `json:"signals"`
		}
		if err := client.Get(context.Background(), "/v1/signals?limit=100", &resp); err != nil {
			return SignalLoadedMsg{Err: err}
		}
		return SignalLoadedMsg{Signals: resp.Signals}
	}
}

// StartStream opens the live stream. Call CloseStream when the session is over.
func (m SignalsModel) StartStream() (SignalsModel, tea.Cmd) {
	if m.apiClient == nil {
		return m, nil
	}
	m.CloseStream()
	m.stream, m.live, m.liveReason = m.apiClient.OpenStream(), api.StreamConnecting, ""
	return m, m.nextBatch()
}

// CloseStream ends the live stream, if there is one.
func (m SignalsModel) CloseStream() {
	if m.stream != nil {
		m.stream.Close()
	}
}

func (m SignalsModel) nextBatch() tea.Cmd {
	stream := m.stream
	return func() tea.Msg { return SignalStreamMsg{stream.Next()} }
}

// CapturesKeys reports whether every key goes to a text field.
func (m SignalsModel) CapturesKeys() bool { return m.filterMode }

// Update handles messages.
func (m SignalsModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	updated, cmd := m.UpdateSignals(msg)
	return updated, cmd
}

// UpdateSignals is the type-safe update method used by AppModel and tests.
func (m SignalsModel) UpdateSignals(msg tea.Msg) (SignalsModel, tea.Cmd) {
	m, cmd := m.update(msg)
	fitTable(&m.table, m.height, m.top(), signalHints)
	return m, cmd
}

func (m SignalsModel) update(msg tea.Msg) (SignalsModel, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case SignalLoadedMsg:
		m.loading = false
		if msg.Err != nil {
			m.err = msg.Err.Error()
			return m, nil
		}
		m.err = ""
		m.signals = mergeSignals(msg.Signals, m.signals)
		m.rebuild()
		return m, nil

	case SignalStreamMsg:
		m.live, m.liveReason = msg.Status, msg.Reason
		if !m.paused && len(msg.Signals) > 0 {
			m.skipped += msg.Skipped
			m.signals = prependSignals(m.signals, msg.Signals)
			m.rebuild()
		}
		var cmds []tea.Cmd
		if msg.Status != api.StreamEnded && m.stream != nil {
			cmds = append(cmds, m.nextBatch())
		}
		if msg.Resumed && !m.paused {
			cmds = append(cmds, m.fetchSignals()) // what was missed
		}
		return m, tea.Batch(cmds...)
	}

	// Delegate to filter input when active.
	if m.filterMode {
		var cmd tea.Cmd
		m.filter, cmd = m.filter.Update(msg)
		m.rebuild()
		return m, cmd
	}

	// Delegate to table.
	t, cmd := m.table.Update(msg)
	m.table = t
	return m, cmd
}

func (m SignalsModel) handleKey(msg tea.KeyMsg) (SignalsModel, tea.Cmd) {
	if m.filterMode {
		switch msg.String() {
		case "esc", "enter":
			m.filterMode = false
			m.filter.Blur()
			return m, nil
		}
		var cmd tea.Cmd
		m.filter, cmd = m.filter.Update(msg)
		m.rebuild()
		return m, cmd
	}

	switch msg.String() {
	case "/":
		m.filterMode = true
		m.filter.Focus()
		return m, textinput.Blink

	case "enter":
		if i := m.table.Cursor(); i >= 0 && i < len(m.shown) && m.shown[i].TraceID != "" {
			traceID := m.shown[i].TraceID
			return m, func() tea.Msg {
				return SignalOpenTraceMsg{TraceID: traceID}
			}
		}
		return m, nil

	case "p":
		m.paused = !m.paused
		if !m.paused {
			return m, m.fetchSignals() // what came meanwhile
		}
		return m, nil

	case "r":
		m.loading = true
		m.err = ""
		cmds := []tea.Cmd{m.fetchSignals(), m.spinner.Tick}
		if m.live == api.StreamEnded {
			var start tea.Cmd
			m, start = m.StartStream()
			cmds = append(cmds, start)
		}
		return m, tea.Batch(cmds...)
	}

	t, cmd := m.table.Update(msg)
	m.table = t
	return m, cmd
}

// prependSignals puts batch, which is oldest first, before signals and trims the
// result to maxSignalRows.
func prependSignals(signals, batch []api.Signal) []api.Signal {
	result := make([]api.Signal, 0, len(signals)+len(batch))
	for _, s := range slices.Backward(batch) {
		result = append(result, s)
	}
	result = append(result, signals...)
	return result[:min(len(result), maxSignalRows)]
}

// signalKey tells signals apart as the server does: an ID alone need not be unique.
type signalKey struct {
	id, app string
	layer   int
	time    int64
}

func keyOf(s api.Signal) signalKey {
	return signalKey{s.ID, s.Source.AppID, s.Layer, s.Timestamp.UnixNano()}
}

// mergeSignals joins what the server has stored with what the stream has brought. It
// takes some seconds until a signal of the stream is stored.
func mergeSignals(stored, streamed []api.Signal) []api.Signal {
	seen := map[signalKey]bool{}
	var result []api.Signal
	for _, s := range slices.Concat(stored, streamed) {
		if k := keyOf(s); !seen[k] {
			seen[k] = true
			result = append(result, s)
		}
	}
	slices.SortStableFunc(result, func(a, b api.Signal) int { return b.Timestamp.Compare(a.Timestamp.Time) })
	return result[:min(len(result), maxSignalRows)]
}

// rebuild fills the table. The same signal stays selected, unless it is the first
// row, which follows the newest.
func (m *SignalsModel) rebuild() {
	cursor := m.table.Cursor()
	var selected *signalKey
	if cursor > 0 && cursor < len(m.shown) {
		k := keyOf(m.shown[cursor])
		selected = &k
	}
	rows := m.buildRows()
	m.table.SetRows(rows)
	cursor = 0
	if selected != nil {
		cursor = max(0, slices.IndexFunc(m.shown, func(s api.Signal) bool { return keyOf(s) == *selected }))
	}
	m.table.SetCursor(cursor)
}

// buildRows converts the signals that match the filter to table rows, and keeps them
// in shown.
func (m *SignalsModel) buildRows() []table.Row {
	filterText := strings.ToLower(m.filter.Value())
	var rows []table.Row
	m.shown = nil

	for _, s := range m.signals {
		if filterText != "" {
			haystack := strings.ToLower(s.Source.AppID + " " + s.Category + fmt.Sprintf("l%d", s.Layer))
			if !strings.Contains(haystack, filterText) {
				continue
			}
		}
		m.shown = append(m.shown, s)

		ts := s.Timestamp.Format("15:04:05")
		layer := fmt.Sprintf("[L%d]", s.Layer)
		sev := abbreviateSeverityInt(s.Severity)
		traceShort := shortID(s.TraceID)
		appShort := truncStr(s.Source.AppID, 14)
		cat := truncStr(s.Category, 22)

		rows = append(rows, table.Row{ts, layer, sev, traceShort, appShort, cat})
	}
	return rows
}

// connection says whether the list is live.
func (m SignalsModel) connection() string {
	status := map[api.StreamStatus]string{
		api.StreamConnecting: "connecting…", api.StreamLive: "live",
		api.StreamRetrying: "not live, connecting again", api.StreamEnded: "not live, [r] to connect",
	}[m.live]
	if m.liveReason != "" {
		status += " (" + truncStr(m.liveReason, 80) + ")"
	}
	if m.paused {
		status += " · PAUSED"
	}
	if m.skipped > 0 {
		status += fmt.Sprintf(" · %d skipped", m.skipped)
	}
	return status
}

const signalHints = "[/] filter  [enter] open trace  [p] pause  [r] refresh  [?] help"

// top returns what is above the table.
func (m SignalsModel) top() string {
	count := fmt.Sprintf("%d signals · %s", len(m.signals), m.connection())
	top := theme.Emphasis.Render("Live Signals") + "  " + theme.Muted.Render(count) + "\n\n"
	if m.loading {
		return top
	}
	if m.err != "" { // the live stream can work without the storage
		top += errorText(m.err, m.width) + "\n" + theme.Muted.Render("[r] retry") + "\n\n"
	}
	if m.filterMode || m.filter.Value() != "" {
		top += theme.Muted.Render("filter: ") + m.filter.View() + "\n\n"
	}
	return top
}

// View renders the signals screen.
func (m SignalsModel) View() string {
	switch {
	case m.loading:
		return theme.Panel.Render(m.top() + m.spinner.View() + " loading…")
	case len(m.signals) == 0 && m.err != "":
		return theme.Panel.Render(strings.TrimRight(m.top(), "\n"))
	case len(m.signals) == 0:
		return theme.Panel.Render(m.top() + theme.Subtle.Render("No signals — press [r] to refresh, or wait for new ones"))
	}
	return m.top() + m.table.View() + "\n" + theme.Muted.Render(signalHints)
}

// Title returns the screen name.
func (m SignalsModel) Title() string { return "Signals" }

// KeyHelp returns local key bindings for the help overlay.
// Only screen-local bindings are returned; global bindings (q, ?, 1-6, tab, esc, ctrl+c)
// are rendered from keys/bindings.go and are NOT duplicated here.
func (m SignalsModel) KeyHelp() []key.Binding {
	return []key.Binding{
		key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter signals")),
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open trace")),
		key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "pause/resume stream")),
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh signals")),
	}
}

// --- helpers ---

func abbreviateSeverity(s string) string {
	switch strings.ToUpper(s) {
	case "CRITICAL":
		return "CRIT"
	case "HIGH":
		return "HI"
	case "MEDIUM":
		return "MD"
	case "LOW":
		return "LO"
	default:
		return string([]rune(s)[:min(4, utf8.RuneCountInString(s))])
	}
}

// abbreviateSeverityInt converts a proto severity integer to a short label.
// Proto Severity enum: 0=UNKNOWN, 1=INFO, 2=LOW, 3=MEDIUM, 4=HIGH, 5=CRITICAL.
func abbreviateSeverityInt(n int) string {
	switch n {
	case 5:
		return "CRIT"
	case 4:
		return "HI"
	case 3:
		return "MD"
	case 2:
		return "LO"
	case 1:
		return "INFO"
	default:
		return "?"
	}
}

func shortID(id string) string {
	if utf8.RuneCountInString(id) <= 8 {
		return id
	}
	return string([]rune(id)[:8]) + "…"
}

// truncStr cuts between characters, never within one: the bytes that remained could
// be a command to a terminal.
func truncStr(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	return string([]rune(s)[:max-1]) + "…"
}
