package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// The dashboard's terminal layer, with Bubble Tea and Lip Gloss: the event
// loop, key decoding, drawing, and handing the terminal to actions. The
// dashboard itself is in dashboard.go.

func (a *app) runDashboard() error {
	a.dashboard = true
	m := &dashboardModel{d: dashboard{a: *a, tool: a.option("@pimux-worktree", "git")}}
	_, err := tea.NewProgram(m, tea.WithContext(a.ctx)).Run()
	return err
}

type tickMsg struct{}

type dashboardModel struct {
	d             dashboard
	width, height int
	offset        int // the first list line shown
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *dashboardModel) Init() tea.Cmd {
	return tea.Batch(m.do(m.d.refresh(false)), tick())
}

func (m *dashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tea.KeyPressMsg:
		return m, m.do(m.d.update(key{msg.String(), msg.Text}))
	case tea.PasteMsg:
		return m, m.do(m.d.update(key{text: msg.Content}))
	case tea.FocusMsg:
		// tmux reports focus when a client switches to the dashboard.
		return m, m.do(m.d.refresh(false))
	case tickMsg:
		return m, tea.Batch(m.do(m.d.refresh(true)), tick())
	}
	return m, m.do(m.d.update(msg))
}

// Queries run in the background on a copy of the app; actions get the terminal.
func (m *dashboardModel) do(e effect) tea.Cmd {
	a := m.d.a
	switch {
	case e.kind == "":
		return nil
	case e.kind == "quit":
		return tea.Quit
	case e.suspends():
		var result doneResult
		return tea.Exec(handOver(func() { result = a.perform(e) }), func(err error) tea.Msg {
			if err != nil {
				result.err = errors.Join(result.err, err)
				result.output += "pimux: " + err.Error() + "\n"
			}
			return result
		})
	}
	return func() tea.Msg { return a.query(e) }
}

// Runs an action in-process while Bubble Tea has released the terminal. The
// action uses the process's own stdio, as in the popup.
type handOver func()

func (f handOver) Run() error        { f(); return nil }
func (handOver) SetStdin(io.Reader)  {}
func (handOver) SetStdout(io.Writer) {}
func (handOver) SetStderr(io.Writer) {}

var (
	plainStyle   = lipgloss.NewStyle()
	boldStyle    = lipgloss.NewStyle().Bold(true)
	headingStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("15"))
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	faintStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	ruleStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	errorStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("167"))
)

// Pi's own two-line logo, from its startup header.
var logo = func() [2]string {
	pink, blue, yellow := lipgloss.Color("#E48A7A"), lipgloss.Color("#4F8EB3"), lipgloss.Color("#EAB65D")
	return [2]string{
		lipgloss.NewStyle().Foreground(pink).Background(blue).Render("▀") +
			lipgloss.NewStyle().Foreground(pink).Render("▀█") + " ",
		lipgloss.NewStyle().Foreground(blue).Render("█▀") + " " + lipgloss.NewStyle().Foreground(yellow).Render("█"),
	}
}()

func (m *dashboardModel) View() tea.View {
	v := tea.View{AltScreen: true, ReportFocus: true}
	if m.width <= 0 || m.height <= 0 {
		return v
	}
	d := &m.d
	top := []string{
		logo[0] + "  " + boldStyle.Render("pimux") + dimStyle.Render(" · "+d.scopeLabel()+" · new sessions: "+d.tool),
		logo[1] + "  " + dimStyle.Render(d.summary()),
		"",
	}
	var bottom []string
	if d.question != "" {
		for _, line := range strings.Split(wrap(d.question, m.width-2), "\n") {
			bottom = append(bottom, "  "+line)
		}
	}
	input := d.filter
	if d.prompt != noPrompt {
		input = d.input
	}
	line := boldStyle.Render("❯") + " " + input
	if input == "" {
		line += dimStyle.Render(d.placeholder())
	}
	rule := ruleStyle.Render(strings.Repeat("─", m.width))
	bottom = append(bottom, rule, line, rule)
	cursor := len(bottom) - 2
	// The shortcuts take the hint's place below the input, as in claude agents.
	if d.help && d.prompt == noPrompt {
		for _, k := range dashboardKeys {
			bottom = append(bottom, "  "+boldStyle.Render(fmt.Sprintf("%-7s", k[0]))+" "+dimStyle.Render(k[1]))
		}
	} else {
		bottom = append(bottom, "  "+dimStyle.Render(strings.ReplaceAll(d.hint(), " | ", " · ")))
	}

	body, selected := m.body()
	height := max(m.height-len(top)-len(bottom), 0)
	// Scroll only as far as needed to show the selected row and the two lines above it.
	off := min(m.offset, max(len(body)-height, 0))
	off = min(off, max(selected-2, 0))
	off = max(off, selected-height+1)
	m.offset = off
	lines := append(top, body[min(off, len(body)):min(off+height, len(body))]...)
	for len(lines) < len(top)+height {
		lines = append(lines, "")
	}
	cursor += len(lines)
	lines = append(lines, bottom...)
	if extra := len(lines) - m.height; extra > 0 {
		lines, cursor = lines[extra:], cursor-extra
	}
	clip := lipgloss.NewStyle().MaxWidth(m.width)
	for i := range lines {
		lines[i] = clip.Render(lines[i])
	}
	v.SetContent(strings.Join(lines, "\n"))
	if d.prompt != failure && cursor >= 0 {
		v.Cursor = tea.NewCursor(min(2+lipgloss.Width(input), m.width-1), cursor)
	}
	return v
}

// The list under its headings, or a failed action's output, and the line to
// keep in view.
func (m *dashboardModel) body() ([]string, int) {
	d := &m.d
	if d.prompt == failure {
		var lines []string
		for _, line := range strings.Split(strings.TrimRight(d.output, "\n"), "\n") {
			// Keep only what a carriage return (git progress) left on screen.
			line = line[strings.LastIndex(line, "\r")+1:]
			for _, part := range strings.Split(wrap(line, m.width-2), "\n") {
				lines = append(lines, "  "+part)
			}
		}
		return lines, len(lines) - 1
	}
	var lines []string
	selected := 0
	if d.err != nil {
		lines = append(lines, "  "+errorStyle.Render("pimux: "+d.err.Error()), "")
	}
	sections := d.sections()
	var c columns
	for _, s := range sections {
		for _, r := range s.rows {
			c.fit(r)
		}
	}
	if text := d.empty(); text != "" {
		lines = append(lines, "  "+dimStyle.Render(text))
	}
	for _, s := range sections {
		lines = append(lines, "  "+headingStyle.Render(s.title))
		for _, r := range s.rows {
			if r.ID == d.selected {
				selected = len(lines)
			}
			lines = append(lines, c.render(r, r.ID == d.selected, m.width))
		}
		lines = append(lines, "")
	}
	return lines, selected
}

// Column widths shared by every row on screen.
type columns struct{ name, project, status, age int }

func rowName(r row) string {
	if r.Location == "" || r.Location == "-" {
		return r.Name
	}
	return r.Name + " " + r.Location
}

func (c *columns) fit(r row) {
	c.name = min(max(c.name, lipgloss.Width(rowName(r))), 32)
	c.project = min(max(c.project, lipgloss.Width(r.Project)), 20)
	c.status = max(c.status, lipgloss.Width(r.Status))
	c.age = max(c.age, lipgloss.Width(r.Age))
}

func (c columns) render(r row, selected bool, width int) string {
	_, icon, _ := stateDisplay(r.State)
	marker, name, rest := "  ", plainStyle, dimStyle
	if selected {
		marker, name, rest = boldStyle.Render("❯")+" ", headingStyle, plainStyle
	}
	line := marker + icon + " " + name.Render(pad(truncate(rowName(r), c.name), c.name)) +
		"  " + rest.Render(pad(truncate(r.Project, c.project), c.project))
	if c.status > 0 {
		line += "  " + rest.Render(pad(r.Status, c.status))
	}
	line += "  " + rest.Render(strings.Repeat(" ", c.age-lipgloss.Width(r.Age))+r.Age)
	if room := width - lipgloss.Width(line) - 2; r.Title != "" && room > 1 {
		line += "  " + faintStyle.Render(truncate(strings.Join(strings.Fields(r.Title), " "), room))
	}
	return line
}

func pad(s string, width int) string {
	return s + strings.Repeat(" ", max(width-lipgloss.Width(s), 0))
}
