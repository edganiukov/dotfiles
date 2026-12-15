package pimux

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type row struct {
	Rank        int
	Since       int64
	ID, Display string
	// The same columns as fields, for the dashboard to lay out itself, with
	// the workspace and Pi's latest action for its main text and details, and
	// the main checkout of its repository (outside Git its own directory) to
	// group by.
	State                                       agentState
	Name, Location, Project, Status, Age, Title string
	Path, Activity, Root                        string
	Session                                     string // tmux name, or the Git branch for a stopped worktree
}

// The rank groups the list: waiting first, then busy, done, idle and stopped.
func stateDisplay(state agentState) (rank int, icon, label string) {
	switch state {
	case wait:
		return 0, "\x1b[1;38;5;167m◆\x1b[0m", "blocked"
	case busy:
		return 1, "\x1b[38;5;214m◌\x1b[0m", "working"
	case done:
		return 2, "\x1b[38;5;142m✤\x1b[0m", "done"
	case "stopped":
		return 4, "\x1b[38;5;245m○\x1b[0m", "stopped"
	default:
		return 3, "\x1b[38;5;142m▢\x1b[0m", "idle"
	}
}

func truncate(text string, width int) string {
	runes := []rune(text)
	if len(runes) > width {
		return string(runes[:width-1]) + "…"
	}
	return text
}

func stateAge(since string, now time.Time) string {
	timestamp, err := strconv.ParseInt(since, 10, 64)
	if err != nil {
		return ""
	}
	seconds := now.Unix() - timestamp
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%dh", seconds/3600)
	default:
		return fmt.Sprintf("%dd", seconds/86400)
	}
}

// An empty status keeps the state's own label; stopped rows pass the reason
// they can or cannot be removed instead.
func makeRow(id, name, location, project string, state agentState, status, age, title string) row {
	if title == name {
		title = ""
	}

	rank, icon, label := stateDisplay(state)
	if status != "" {
		label = status
	}
	r := row{Rank: rank, ID: id, Display: fmt.Sprintf("%s %-20s %-5s %-14s %-8s %4s  %s",
		icon, truncate(name, 20), location, truncate(project, 14), label, age, truncate(title, 40))}
	r.State, r.Name, r.Location, r.Project, r.Status, r.Age, r.Title = state, name, location, project, status, age, title
	return r
}

var managedDirectory = regexp.MustCompile(`^(.*)/\.worktrees/[^/]+(/.*)?$`)

// Pi's editor sits between the bottom two rule lines, above its footer.
// Their indexes: top is -1 with only one rule, and bottom too with none.
func editorRules(lines []string) (top, bottom int) {
	top, bottom = -1, -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "──") {
			if bottom >= 0 {
				return i, bottom
			}
			bottom = i
		}
	}
	return top, bottom
}

// Pi's blocking prompt replaces the editor between the bottom two rule lines.
// Its first nonblank line is the question, not the choices, hints or footer.
func promptQuestion(screen string) string {
	lines := strings.Split(screen, "\n")
	top, bottom := editorRules(lines)
	if bottom < 0 {
		return ""
	}
	for _, line := range lines[top+1 : bottom] {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(line)
		}
	}
	return ""
}
