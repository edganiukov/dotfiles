package main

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
	Sidebar     string
	// The same columns as fields, for the dashboard to lay out itself, with
	// the workspace and Pi's latest action for its main text and details, and
	// the main checkout of its repository (outside Git its own directory) to
	// group by.
	State                                       agentState
	Name, Location, Project, Status, Age, Title string
	Path, Activity, Root                        string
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
func makeRow(id, session, location, project string, state agentState, status, age, title string, sidebarWidth int) row {
	if title == session {
		title = ""
	}

	rank, icon, label := stateDisplay(state)
	if status != "" {
		label = status
	}
	r := row{Rank: rank, ID: id, Display: fmt.Sprintf("%s %-12s %-5s %-14s %-8s %4s  %s",
		icon, truncate(session, 12), location, truncate(project, 14), label, age, truncate(title, 40))}
	r.State, r.Name, r.Location, r.Project, r.Status, r.Age, r.Title = state, session, location, project, status, age, title
	if sidebarWidth > 0 {
		// The icon carries live state; stopped rows keep their cleanup status.
		// Leave room for fzf's pointer and gutter, with age at the right edge.
		detail := project
		if status != "" {
			detail = status + " · " + project
		}
		summary := strings.Join(strings.Fields(truncate(session, 12)+" · "+detail), " ")
		textWidth := max(sidebarWidth-7-len(age), 1)
		r.Sidebar = fmt.Sprintf("%s %-*s %s", icon, textWidth, truncate(summary, textWidth), age)
	}
	return r
}

func sidebarCounts(text string) string {
	var counts [5]int
	for _, record := range strings.Split(text, "\x00") {
		rank, _, _ := strings.Cut(record, sep)
		if n, err := strconv.Atoi(rank); err == nil && n >= 0 && n < len(counts) {
			counts[n]++
		}
	}
	var parts []string
	for i, state := range []agentState{wait, busy, done, "", "stopped"} {
		_, icon, _ := stateDisplay(state)
		parts = append(parts, fmt.Sprintf("%s %d", icon, counts[i]))
	}
	return strings.Join(parts, "  ")
}

var managedDirectory = regexp.MustCompile(`^(.*)/\.worktrees/[^/]+(/.*)?$`)

// Pi's blocking prompt replaces the editor between the bottom two rule lines.
// Its first nonblank line is the question, not the choices, hints or footer.
func promptQuestion(screen string) string {
	lines := strings.Split(screen, "\n")
	rules, question := 0, ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if strings.Contains(line, "──") {
			rules++
			if rules == 2 {
				break
			}
			continue
		}
		if rules == 1 && strings.TrimSpace(line) != "" {
			question = strings.TrimSpace(line)
		}
	}
	return question
}
