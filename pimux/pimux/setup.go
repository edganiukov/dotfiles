package pimux

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// A read-only Pi install or a bad binding should not disable the dashboard.
// Explicit init, unlike automatic setup, reports failures to the caller.
func (a *app) warnSetup(err error) {
	if err != nil {
		fmt.Fprintln(a.errOut, "pimux: setup:", err)
	}
}

func (a *app) initTmux(force bool) error {
	info, err := os.Stat(a.exe)
	if err != nil {
		return err
	}
	stamp := fmt.Sprintf("%d:%d:%s", info.ModTime().UnixNano(), info.Size(), a.exe)
	previous, err := a.output("tmux", "show-option", "-gqv", "@pimux_init")
	if err != nil {
		// Outside tmux there may not be a server yet. Don't start one
		// just for init; the first dashboard or new session sets it up.
		if os.Getenv("TMUX") == "" && exitCode(err) == 1 {
			return nil
		}
		return err
	}
	if !force && previous == stamp {
		return nil
	}
	// Pi needs the current executable even if a format or binding fails.
	if err := a.run("tmux", "set-option", "-gu", "@pimux_init", ";",
		"set-option", "-g", "@pimux_binary", a.exe); err != nil {
		return err
	}
	if err := a.configureTmux(); err != nil {
		return err
	}
	return a.run("tmux", "set-option", "-g", "@pimux_init", stamp)
}

// Keep the exact previous fragment, not the whole format. A config reload
// may restore the marker, or the user may edit the text around our fragment.
func (a *app) interpolate(name, replacement string, options ...string) error {
	marker := "#{" + name + "}"
	fragment := "@" + name + "_fragment"
	previous, err := a.output("tmux", "show-option", "-gqv", fragment)
	if err != nil {
		return err
	}
	// A failed query must not consume a marker without recording its replacement.
	var args []string
	for _, option := range options {
		value, err := a.output("tmux", "show-option", "-gqv", option)
		if err != nil {
			return err
		}
		next := value
		switch {
		case strings.Contains(value, marker):
			next = strings.ReplaceAll(value, marker, replacement)
		case previous != "" && strings.Contains(value, previous):
			next = strings.ReplaceAll(value, previous, replacement)
		case option == "status-right" && strings.HasPrefix(value, "#{?window_bigger,"),
			option != "status-right" && (value == "#I:#W#F" || value == "#I:#W#{?window_flags,#{window_flags}, }"):
			// Stock window labels and status-right. Other custom formats
			// without a marker are deliberately left alone.
			next = replacement + value
		}
		if next != value {
			args = append(args, "set-option", "-g", option, next, ";")
		}
	}
	return a.run("tmux", append(args, "set-option", "-g", fragment, replacement)...)
}

// Respect a user's existing binding on a default key. An explicit @pimux
// key opts in to replacing it, as does tmux's stock Left binding.
func (a *app) bind(option, key string, args ...string) error {
	if custom := a.option(option, ""); custom != "" {
		key = custom
	} else if current, err := a.output("tmux", "list-keys", "-T", "prefix", key); err == nil &&
		!strings.HasSuffix(current, " Left select-pane -L") {
		note, _ := a.output("tmux", "list-keys", "-N", "-T", "prefix", key)
		if !strings.HasSuffix(note, " pimux") {
			return nil
		}
	}
	return a.run("tmux", append([]string{"bind-key", "-N", "pimux", key}, args...)...)
}

func (a *app) configureTmux() error {
	// Fold every pane, including the active pane in the selected window.
	// A live Pi pane with no published state is idle; other panes stay unmarked.
	// Wrap the quietest states first so waiting wins over done, busy and idle.
	states := "#{P:#{?" + piPane + ",#{?@agent_state,#{@agent_state},idle},}}"
	indicator := ""
	for _, s := range []struct{ name, icon, style string }{
		{"idle", "▢", "#[fg=#B8BB26]"},
		{"busy", "◌", "#[fg=#FABD2F]"},
		{"done", "✤", "#[fg=#B8BB26]"},
		{"wait", "◆", "#[fg=#FB4934]#[bold]"},
	} {
		icon := a.option("@pimux-"+s.name+"-icon", s.icon)
		style := a.option("@pimux-"+s.name+"-style", s.style)
		indicator = "#{?#{m:*" + s.name + "*," + states + "}," + style + icon + "#[default] ," + indicator + "}"
	}
	if err := a.interpolate("pimux", indicator, "window-status-format", "window-status-current-format"); err != nil {
		return err
	}
	if err := a.interpolate("pimux_blocked", "#("+shellQuote(a.exe)+" status)", "status-right"); err != nil {
		return err
	}
	// The dashboard needs no fzf. run-shell has no TMUX_PANE, so set it.
	if err := a.bind("@pimux-native-key", "Left", "run-shell", "-b",
		"TMUX_PANE='#{pane_id}' "+shellQuote(a.exe)); err != nil {
		return err
	}
	if _, err := exec.LookPath("fzf"); err != nil {
		return a.run("tmux", "display-message", "pimux: fzf not found on PATH, agent list unbound")
	}
	return a.bind("@pimux-key", "a", "display-popup", "-E",
		"-w", a.option("@pimux-width", "50%"), "-h", a.option("@pimux-height", "30%"),
		"-d", "#{pane_current_path}", shellQuote(a.exe)+" list")
}
