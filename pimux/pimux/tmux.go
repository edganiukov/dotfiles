package pimux

import (
	"fmt"
	"strings"
)

const sep = "\x1f"
const piPane = "#{&&:#{==:#{pane_dead},0},#{||:#{==:#{@agent_name},pi},#{==:#{pane_current_command},pi}}}"

const paneFormat = "#{pane_id}" + sep + "#{session_id}" + sep + "#{session_name}" + sep +
	"#{window_index}.#{pane_index}" + sep + "#{pane_current_path}" + sep + "#{@agent_state}" + sep +
	"#{@agent_since}" + sep + "#{@agent_session}" + sep + piPane + sep +
	"#{@pimux_workspace}" + sep + "#{@pimux_agent_workspace}" + sep + "#{@pimux_native}" + sep + "#{@agent_activity}" + sep + "#{@agent_session_id}"

type agentState string

const (
	busy agentState = "busy"
	done agentState = "done"
	wait agentState = "wait"
)

type pane struct {
	ID, SessionID, Session, Location, Path string
	State                                  agentState
	Since, Title                           string
	Pi                                     bool
	Workspace, AgentWorkspace              string
	Native                                 bool   // the dashboard's pane, never an agent or a workspace user
	Activity                               string // Pi's latest action, from its extension
	PiID                                   string
}

func parsePane(line string) (pane, error) {
	f := strings.Split(line, sep)
	if len(f) != 14 || f[0] == "" {
		return pane{}, fmt.Errorf("invalid tmux pane record")
	}
	return pane{f[0], f[1], f[2], f[3], f[4], agentState(f[5]), f[6], f[7], f[8] == "1", f[9], f[10], f[11] == "1", f[12], f[13]}, nil
}

func (p pane) label() string {
	if p.Title != "" && p.Title != p.Session {
		return p.Session + " (" + p.Title + ")"
	}
	return p.Session
}
