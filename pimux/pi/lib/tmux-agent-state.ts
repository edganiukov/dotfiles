/**
 * Publishes coding agent state to the tmux pane pi runs in. The @agent_state
 * pane option is the contract shared with pimux's Go tmux integration.
 *
 * Only the parent index.ts is an extension. No-op outside tmux.
 */

import { execFile } from "node:child_process";
import { promisify } from "node:util";

export type AgentState = "busy" | "done" | "wait";

const pane = process.env.TMUX ? process.env.TMUX_PANE : undefined;

export const inTmux = Boolean(pane);

// A standalone binary need not be on the PATH of the shell that started Pi.
let pimux = "pimux";
const run = promisify(execFile);

async function runPimux(...args: string[]) {
	const options = { timeout: 10_000 };
	try {
		await run(pimux, args, options);
	} catch (error) {
		// The standalone binary may have moved since the server was set up.
		if ((error as NodeJS.ErrnoException).code !== "ENOENT" || pimux === "pimux") throw error;
		pimux = "pimux";
		await run(pimux, args, options);
	}
}

/**
 * Publish a state, or clear the pane's state when called with nothing.
 *
 * Also stamps @agent_since with when the state changed, so the list can show
 * how long an agent has been done or blocked. tmux's own window_activity is
 * no use for that: it ticks on any output, including pi's own spinner.
 */
export function publish(state?: AgentState) {
	if (!pane) return;

	const since = String(Math.floor(Date.now() / 1000));
	const args = state
		? ["set-option", "-p", "-t", pane, "@agent_state", state, ";",
			"set-option", "-p", "-t", pane, "@agent_since", since]
		: ["set-option", "-pu", "-t", pane, "@agent_state", ";",
			"set-option", "-pu", "-t", pane, "@agent_since"];

	// Redraw now instead of waiting for the next status-interval tick.
	execFile("tmux", args, () => execFile("tmux", ["refresh-client", "-S"], () => {}));
}

// tmux treats a trailing semicolon as a command separator even in argv.
function optionValue(text: string) {
	return text.replace(/;$/, "\\;");
}

function sessionOption(target: string, label?: string) {
	// list-panes returns unescaped records delimited by newline and U+001F.
	label = label?.replace(/[\x00-\x1f\x7f]+/g, " ").trim();
	return label
		? ["set-option", "-p", "-t", target, "@agent_session", optionValue(label)]
		: ["set-option", "-pu", "-t", target, "@agent_session"];
}

/** Publish identity before protect saves the session and locks its worktree. */
export async function publishName(name?: string, label?: string, id?: string) {
	if (!pane) return;

	const args = name
		? ["set-option", "-p", "-t", pane, "@agent_name", name]
		: ["set-option", "-pu", "-t", pane, "@agent_name"];

	const identity = id
		? ["set-option", "-p", "-t", pane, "@agent_session_id", id]
		: ["set-option", "-pu", "-t", pane, "@agent_session_id"];
	// protect and release parse the pane record, so replace any stale identity first.
	const { stdout } = await run("tmux", [...args, ";", ...sessionOption(pane, label), ";", ...identity,
		";", "show-option", "-gqv", "@pimux_binary"]);
	pimux = stdout.trimEnd() || "pimux";
	await runPimux(name === "pi" ? "protect" : "release", pane);
}

/** Show the pimux dashboard, if one is running. Without pimux this does nothing. */
export function pimuxBack() {
	if (!pane) return;

	void runPimux("back").catch(() => {});
}

let activityShown: string | undefined;
let activityNext: string | undefined;
let activityAt = 0;
let activityTimer: ReturnType<typeof setTimeout> | undefined;

function setActivity(text?: string) {
	if (!pane || text === activityShown) return;
	activityShown = text;
	activityAt = Date.now();
	const args = text
		? ["set-option", "-p", "-t", pane, "@agent_activity", optionValue(text)]
		: ["set-option", "-pu", "-t", pane, "@agent_activity"];
	execFile("tmux", args, () => {});
}

/**
 * Publish what the agent last did, for the pimux dashboard's detail line: one
 * line of at most 80 characters. Calls reach tmux at most twice a second, with
 * the latest text; nothing clears it at once.
 */
export function publishActivity(text?: string) {
	if (!pane) return;
	clearTimeout(activityTimer);
	activityTimer = undefined;
	if (text !== undefined) {
		text = (text.split("\n").find((line) => line.trim()) ?? "").replace(/[\x00-\x1f\x7f]/g, " ").trim();
		if (text.length > 80) text = `${text.slice(0, 79)}…`;
		if (!text) return;
	}
	const wait = activityAt + 500 - Date.now();
	if (text === undefined || wait <= 0) return setActivity(text);
	activityNext = text;
	activityTimer = setTimeout(() => {
		activityTimer = undefined;
		setActivity(activityNext);
	}, wait);
}

/** Label this pane's agent session for the agent list, or clear it. */
export function publishSession(label?: string) {
	if (pane) execFile("tmux", sessionOption(pane, label), () => {});
}
