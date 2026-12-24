package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

func (m *tuiModel) updateTableLayout() {
	if m.windowWidth == 0 || m.windowHeight == 0 {
		return
	}
	start := time.Now()
	defer m.perf.record(perfEventLayout, len(m.results), start)
	columns := buildColumns(addSortIndicators(m.baseHeaders, m.sortColumn, m.sortAscending), m.windowWidth, m.mode, m.showUnlock)
	m.table.SetColumns(columns)
	m.table.SetWidth(m.windowWidth)
	m.help.setWidth(m.windowWidth)
	reserved := 2
	if m.detailVisible && m.detailResult != nil {
		detailHeight := m.detailPanelHeight()
		if detailHeight > 0 {
			reserved += detailHeight + 1
		}
	}
	if warningHeight := m.warningsHeight(); warningHeight > 0 {
		reserved += warningHeight + 1
	}
	helpHeight := m.help.height()
	if helpHeight > 0 {
		reserved += helpHeight + 1
	}
	tableHeight := max(6, m.windowHeight-reserved)
	m.table.SetHeight(tableHeight)
}

func (m tuiModel) progressLine() string {
	elapsed := time.Since(m.startTime)
	eta := formatETA(elapsed, m.currentProxy, m.totalProxies)
	state := "Testing"
	if !m.testing {
		state = "Completed"
	}
	info := fmt.Sprintf("%s %d/%d", state, m.currentProxy, m.totalProxies)
	metrics := fmt.Sprintf("Elapsed %s | ETA %s", formatDuration(elapsed), eta)
	barWidth := 40
	if m.windowWidth > 0 {
		available := min(max(m.windowWidth-lipgloss.Width(info)-lipgloss.Width(metrics)-lipgloss.Width(" | ")-1, 10), 40)
		barWidth = available
	}
	progressModel := m.progress
	progressModel.Width = barWidth
	bar := progressModel.View()
	return fmt.Sprintf("%s %s | %s", info, bar, metrics)
}

const (
	// maxVisibleWarnings keeps a subscription full of broken nodes from pushing
	// the table off the screen, the complete list is printed once the TUI exits.
	maxVisibleWarnings = 3
	warningMarker      = "[!] "
)

var warningStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))

// warningsView renders the load-time warnings below the results table
func (m tuiModel) warningsView() string {
	if len(m.warnings) == 0 {
		return ""
	}
	width := 0
	if m.windowWidth > 0 {
		width = m.windowWidth - 2
	}
	lines := make([]string, 0, maxVisibleWarnings+1)
	for _, warning := range m.warnings[:min(len(m.warnings), maxVisibleWarnings)] {
		lines = append(lines, warningStyle.Render(truncateWidth(warningMarker+warning, width)))
	}
	if remaining := len(m.warnings) - maxVisibleWarnings; remaining > 0 {
		lines = append(lines, warningStyle.Render(truncateWidth(fmt.Sprintf("... and %d more warnings", remaining), width)))
	}
	return lipgloss.JoinVertical(lipgloss.Left, lines...)
}

// warningsHeight is the number of rows the warnings take, zero without warnings.
func (m tuiModel) warningsHeight() int {
	if len(m.warnings) == 0 {
		return 0
	}
	return lipgloss.Height(m.warningsView())
}

// truncateWidth cuts text to width display cells, appending an ellipsis when
// something was cut. A width of zero or less disables truncation.
func truncateWidth(text string, width int) string {
	if width <= 0 {
		return text
	}
	return runewidth.Truncate(text, width, "...")
}

func formatDuration(value time.Duration) string {
	if value < 0 {
		value = 0
	}
	seconds := int(value.Seconds())
	hours := seconds / 3600
	minutes := (seconds % 3600) / 60
	remainingSeconds := seconds % 60
	if hours > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, remainingSeconds)
	}
	return fmt.Sprintf("%02d:%02d", minutes, remainingSeconds)
}

func formatETA(elapsed time.Duration, current, total int) string {
	if current <= 0 || total <= 0 {
		return "N/A"
	}
	progress := float64(current) / float64(total)
	if progress <= 0 {
		return "N/A"
	}
	estimatedTotal := time.Duration(float64(elapsed) / progress)
	remaining := max(estimatedTotal-elapsed, 0)
	return formatDuration(remaining)
}

func timerTickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg {
		return timerTickMsg{}
	})
}
