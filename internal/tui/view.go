package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	lipgloss "charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// A restrained palette: dim for secondary text, one accent for selection,
// red/green/yellow reserved for errors, success and questions.
var (
	dimStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#565f89"))
	errStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#f7768e")).Bold(true)
	okStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("#9ece6a"))
	warnStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("#e0af68")).Bold(true)
	accentStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#7aa2f7")).Bold(true)
	titleStyle  = lipgloss.NewStyle().Bold(true)
)

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "pocket"
	return v
}

func (m *model) render() string {
	w := max(1, m.width)
	return lipgloss.JoinVertical(lipgloss.Top,
		m.renderHeader(w),
		m.renderBody(w),
		m.renderStatus(w),
		m.renderLegend(w),
	)
}

func (m *model) renderHeader(w int) string {
	state := "connecting…"
	if m.haveSnap {
		state = plainLine(m.snap.State)
		if state == "" {
			state = "unknown"
		}
	}
	online := "offline"
	if m.haveSnap && m.snap.Online {
		online = "online"
	}
	batt := "batt —"
	if m.haveSnap && m.snap.Battery >= 0 {
		batt = fmt.Sprintf("batt %d%%", m.snap.Battery)
	}

	line := strings.Join([]string{
		titleStyle.Render("pocket"),
		stateSeg(state),
		dimStyle.Render(batt),
		onlineSeg(online),
		dimStyle.Render(fmt.Sprintf("%d clips", len(m.clips))),
	}, dimStyle.Render(" · "))
	return fit(line, w)
}

func stateSeg(state string) string {
	if state == "recording" {
		return warnStyle.Render(state)
	}
	return dimStyle.Render(state)
}

func onlineSeg(s string) string {
	if s == "online" {
		return okStyle.Render(s)
	}
	return dimStyle.Render(s)
}

func (m *model) renderBody(w int) string {
	switch m.mode {
	case modeSearchResults:
		return m.renderResults(w)
	case modeViewer:
		return m.renderViewer(w)
	default:
		return m.renderClipList(w)
	}
}

func (m *model) renderClipList(w int) string {
	rows := m.pageSize()
	lines := make([]string, 0, rows+1)
	lines = append(lines, fit(dimStyle.Render(
		"date  name  duration  flags: L local · R on recorder · T transcript · S summary"), w))

	if len(m.clips) == 0 {
		notice := "no recordings"
		if !m.haveSnap {
			notice = "waiting for the recorder"
		} else if !m.snap.Online {
			notice = "no local recordings yet"
		}
		lines = append(lines, fit(dimStyle.Render(notice), w))
		return lipgloss.JoinVertical(lipgloss.Top, lines...)
	}

	end := min(len(m.clips), m.listTop+rows)
	for i := m.listTop; i < end; i++ {
		lines = append(lines, m.clipRow(i, w))
	}
	for n := end - m.listTop; n < rows; n++ {
		lines = append(lines, "")
	}
	return lipgloss.JoinVertical(lipgloss.Top, lines...)
}

func (m *model) clipRow(i, w int) string {
	c := m.clips[i]
	marker := "  "
	if i == m.cursor {
		marker = accentStyle.Render("▸")
	}
	line := fmt.Sprintf("%s %s  %s  %s", marker, c.Date, c.Name, formatDuration(c.Duration))
	if flags := flagLetters(c); flags != "" {
		line += "  " + dimStyle.Render(flags)
	}
	return fit(line, w)
}

func flagLetters(c Clip) string {
	var b strings.Builder
	if c.Local {
		b.WriteString("L")
	}
	if c.Remote {
		b.WriteString("R")
	}
	if c.Transcript {
		b.WriteString("T")
	}
	if c.Summary {
		b.WriteString("S")
	}
	return b.String()
}

func (m *model) renderResults(w int) string {
	rows := m.pageSize()
	lines := make([]string, 0, rows+1)
	lines = append(lines, fit(
		accentStyle.Render(fmt.Sprintf("search: %s — %d results", m.query, len(m.hits)))+
			dimStyle.Render("  enter opens transcript · esc back"), w))

	if len(m.hits) == 0 {
		lines = append(lines, dimStyle.Render("no results"))
		return lipgloss.JoinVertical(lipgloss.Top, lines...)
	}

	start := m.hitTop()
	end := min(len(m.hits), start+rows)
	for i := start; i < end; i++ {
		lines = append(lines, m.hitRow(i, w))
	}
	for n := end - start; n < rows; n++ {
		lines = append(lines, "")
	}
	return lipgloss.JoinVertical(lipgloss.Top, lines...)
}

// hitTop is the first hit line of the window; it keeps the selection visible.
func (m *model) hitTop() int {
	return max(0, m.hitCursor-m.pageSize()+1)
}

func (m *model) hitRow(i, w int) string {
	hit := m.hits[i]
	label := dimStyle.Render(clipLabel(hit.Clip))
	marker := "  "
	if i == m.hitCursor {
		marker = accentStyle.Render("▸")
	}
	budget := w - 2 - 2 - ansi.StringWidth(clipLabel(hit.Clip))
	excerpt := ansi.Truncate(hit.Excerpt, max(0, budget), "…")
	return fit(marker+excerpt+"  "+label, w)
}

func (m *model) renderViewer(w int) string {
	rows := m.pageSize()
	lines := make([]string, 0, rows+1)
	lines = append(lines, fit(
		titleStyle.Render(m.viewTitle)+dimStyle.Render("  esc close"), w))

	end := min(len(m.viewLines), m.viewTop+rows)
	for i := m.viewTop; i < end; i++ {
		lines = append(lines, m.viewLines[i])
	}
	for n := end - m.viewTop; n < rows; n++ {
		lines = append(lines, "")
	}
	return lipgloss.JoinVertical(lipgloss.Top, lines...)
}

func (m *model) renderStatus(w int) string {
	var line string
	if m.mode == modeSearchInput {
		line = dimStyle.Render("search: ") + accentStyle.Render(m.query) + "█"
		if m.status != "" && m.statusKind != statusNone {
			line += "  " + m.styledStatus()
		}
	} else {
		line = m.styledStatus()
	}
	return fit(line, w)
}

func (m *model) styledStatus() string {
	switch m.statusKind {
	case statusBusy:
		if m.op != nil {
			elapsed := time.Since(m.op.started).Truncate(time.Second)
			return accentStyle.Render(fmt.Sprintf("%s · %s · esc cancels", elapsed, m.status))
		}
		return accentStyle.Render(m.status)
	case statusOK:
		return okStyle.Render(m.status)
	case statusWarn:
		return warnStyle.Render(m.status)
	case statusErr:
		return errStyle.Render(m.status)
	}
	return ""
}

func (m *model) renderLegend(w int) string {
	return dimStyle.Render(m.legend(w))
}

func (m *model) legend(w int) string {
	var s string
	switch m.mode {
	case modeSearchInput:
		s = "type · enter search · backspace delete · esc back"
	case modeSearchResults:
		s = "↑↓ move · enter open transcript · / new search · esc back"
	case modeViewer:
		s = "↑↓/jk scroll · pgup/pgdn · home/end · esc close"
	case modeConfirmDelete:
		s = "y delete · n/esc cancel"
	default:
		s = "↑↓/jk move · enter open · d/w download · s summary · / search · r record · p pause · x delete · R refresh · esc cancel · q quit"
	}
	return ansi.Wrap(s, w, "")
}

// fit truncates a line to w display cells so the layout never wraps.
func fit(s string, w int) string {
	if ansi.StringWidth(s) > w {
		return ansi.Truncate(s, w, "…")
	}
	return s
}

func plainLine(s string) string {
	return strings.ReplaceAll(plainText(s), "\n", " ")
}

func plainText(s string) string {
	s = ansi.Strip(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || (r >= 0x20 && r < 0x7f) || r > 0x9f {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func wrapText(s string, w int) []string {
	return strings.Split(ansi.Wrap(s, max(1, w), ""), "\n")
}

func formatDuration(sec int) string {
	if sec <= 0 {
		return "—"
	}
	h, rem := sec/3600, sec%3600
	m, s := rem/60, rem%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}
