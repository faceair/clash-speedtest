package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/faceair/clash-speedtest/speedtester"
)

func newSizedModel(width, height int) tuiModel {
	model := NewTUIModel(speedtester.SpeedModeDownload, 1, make(chan *speedtester.Result, 1))
	model.windowWidth = width
	model.windowHeight = height
	return model
}

func TestWarningsViewShowsFirstWarningsAndFoldsTheRest(t *testing.T) {
	model := newSizedModel(80, 20)
	model.SetWarnings([]string{"first", "second", "third", "fourth", "fifth"})

	warningsView := model.warningsView()
	for _, want := range []string{"[!] first", "[!] second", "[!] third", "... and 2 more warnings"} {
		if !strings.Contains(warningsView, want) {
			t.Fatalf("expected warnings view to contain %q, got %q", want, warningsView)
		}
	}
	if strings.Contains(warningsView, "fourth") {
		t.Fatalf("expected the fourth warning to be folded, got %q", warningsView)
	}
	if lipgloss.Height(warningsView) != maxVisibleWarnings+1 {
		t.Fatalf("expected %d warning lines, got %d", maxVisibleWarnings+1, lipgloss.Height(warningsView))
	}
}

func TestWarningsViewStaysWithinWindowWidth(t *testing.T) {
	model := newSizedModel(40, 20)
	model.SetWarnings([]string{strings.Repeat("x", 200)})

	warningsView := model.warningsView()
	if width := lipgloss.Width(warningsView); width > model.windowWidth-2 {
		t.Fatalf("expected the warning to be truncated to %d columns, got %d: %q", model.windowWidth-2, width, warningsView)
	}
	if !strings.Contains(warningsView, "...") {
		t.Fatalf("expected the truncated warning to end with an ellipsis, got %q", warningsView)
	}
}

func TestWarningsViewWithoutWarnings(t *testing.T) {
	model := newSizedModel(80, 20)

	if warningsView := model.warningsView(); warningsView != "" {
		t.Fatalf("expected no warnings view, got %q", warningsView)
	}
	if strings.Contains(model.View(), warningMarker) {
		t.Fatalf("expected the view without warnings not to show the marker, got %q", model.View())
	}
}

func TestWarningsReserveTableHeight(t *testing.T) {
	plain := newSizedModel(80, 20)
	plain.updateTableLayout()

	withWarnings := newSizedModel(80, 20)
	withWarnings.SetWarnings([]string{"first", "second"})
	withWarnings.updateTableLayout()

	// Two warning lines plus the blank line separating them from the table.
	if reserved := plain.table.Height() - withWarnings.table.Height(); reserved != 3 {
		t.Fatalf("expected the warnings to reserve 3 rows, got %d", reserved)
	}
	if !strings.Contains(withWarnings.View(), "[!] first") {
		t.Fatalf("expected the view to show the warnings, got %q", withWarnings.View())
	}
}
