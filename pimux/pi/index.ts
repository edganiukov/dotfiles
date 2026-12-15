/**
 * tmux Extension
 *
 * Publishes pi's state to the tmux pane it runs in so the tab gets flagged when
 * pi finishes a turn, and labels the pane with this session's name so the agent
 * list can tell two pi sessions in the same project apart.
 *
 * It also names the window "pi": tmux takes the automatic name from the process
 * image, which for pi is node, and macOS ignores the process.title pi sets.
 *
 * Any blocking ctx.ui prompt, from any extension, flags the pane as waiting and
 * sends a desktop notification. pi fires ui_prompt_start/ui_prompt_end around
 * every select/confirm/input/editor/custom call and coalesces nested prompts,
 * so this covers permission gates, review pickers and the like in one place.
 *
 * While supervisor.ts workers run ("supervisor:workers" events) the pane stays
 * busy even when the supervisor itself is idle; its monitors do not count.
 *
 * ← with an empty editor and no prompt open runs `pimux back`, which shows the
 * pimux dashboard if one is running; every other key passes through.
 *
 * The latest tool call, and once settled the first line of the final answer,
 * go to the pane as well, for the main text of the agent's row in the dashboard.
 */

import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { notify } from "./lib/notify.ts";
import {
	type AgentState,
	inTmux,
	pimuxBack,
	publish,
	publishActivity,
	publishName,
} from "./lib/tmux-agent-state.ts";

// pi only names a session when asked to, so fall back to a short id to keep
// unnamed sessions distinguishable.
function sessionLabel(ctx: ExtensionContext): string | undefined {
	const name = ctx.sessionManager.getSessionName();
	if (name) return name;

	const id = ctx.sessionManager.getSessionId();
	return id ? id.slice(0, 8) : undefined;
}

// A failed save or lock must be visible without disabling labels, keys or cleanup.
async function publishIdentity(ctx: ExtensionContext, name?: string, label?: string) {
	try {
		await publishName(name, name ? label ?? sessionLabel(ctx) : undefined, name ? ctx.sessionManager.getSessionId() : undefined);
	} catch (error) {
		let reason = error instanceof Error ? error.message.trim() : String(error);
		if ((error as NodeJS.ErrnoException).code === "ENOENT") reason += "; check PATH and run pimux init";
		const message = `pimux: ${name ? "session startup" : "worktree release"}: ${reason}`;
		if (ctx.hasUI) ctx.ui.notify(message, "warning");
		else console.error(message);
	}
}

// A tool call in a few words: the command for bash, the path for tools with one.
function describeTool(name: string, args: Record<string, unknown>, cwd: string): string {
	if (name === "bash" && typeof args.command === "string") return `bash: ${args.command.trim()}`;
	if (typeof args.path !== "string") return name;
	const path = args.path.startsWith(`${cwd}/`) ? args.path.slice(cwd.length + 1) : args.path;
	return `${name} ${path}`;
}

export default function (pi: ExtensionAPI) {
	if (!inTmux) return;

	// What the pane showed before a prompt took over, so ending the prompt puts
	// it back rather than always claiming "busy": a /review picker opened from
	// an idle session should return to idle, not look like a running turn.
	let beforePrompt: AgentState | undefined;
	let current: AgentState | undefined;
	let workers = 0;
	let idle = true;
	let prompting = false;
	let answer = "";
	let stopKeys: (() => void) | undefined;

	function setState(state?: AgentState) {
		current = state;
		publish(state);
	}

	pi.on("session_start", async (_event, ctx) => {
		setState();
		await publishIdentity(ctx, "pi");
		if (ctx.mode !== "tui") return;
		stopKeys = ctx.ui.onTerminalInput((data) => {
			if ((data !== "\x1b[D" && data !== "\x1bOD") || prompting || ctx.ui.getEditorText() !== "") return undefined;
			pimuxBack();
			return { consume: true };
		});
	});

	pi.on("session_info_changed", async (event, ctx) => {
		// A rename can be followed immediately by /new or shutdown, before a refresh.
		await publishIdentity(ctx, "pi", event.name);
	});

	pi.on("session_shutdown", async (_event, ctx) => {
		stopKeys?.();
		stopKeys = undefined;
		publishActivity();
		setState();
		await publishIdentity(ctx);
	});

	pi.events.on("supervisor:workers", (data) => {
		workers = (data as { running: number }).running;
		if (workers || !idle) return;
		// The last worker finished while the supervisor was idle: no report turn may follow.
		if (current === "busy") setState("done");
		if (beforePrompt === "busy") beforePrompt = "done";
	});

	pi.on("agent_start", async (_event, ctx) => {
		idle = false;
		answer = "";
		if (ctx.mode === "tui") setState("busy");
	});

	pi.on("tool_execution_start", async (event, ctx) => {
		if (ctx.mode === "tui") publishActivity(describeTool(event.toolName, event.args ?? {}, ctx.cwd));
	});

	pi.on("message_end", async (event) => {
		const message = event.message;
		if (message.role !== "assistant") return;
		const text = message.content.flatMap((part) => (part.type === "text" ? [part.text] : [])).join("\n");
		if (text.trim()) answer = text;
	});

	// agent_settled, not agent_end: pi may still retry, compact, or run follow-ups.
	pi.on("agent_settled", async (_event, ctx) => {
		idle = true;
		if (ctx.mode !== "tui") return;
		setState(workers ? "busy" : "done");
		if (answer) publishActivity(answer);
	});

	pi.on("ui_prompt_start", async (event, ctx) => {
		if (ctx.mode !== "tui") return;
		prompting = true;
		beforePrompt = current;
		setState("wait");
		const label = sessionLabel(ctx) ?? "pi";
		notify(`${label} needs input`, event.title ?? `Waiting on a ${event.kind} prompt`);
	});

	pi.on("ui_prompt_end", async (_event, ctx) => {
		if (ctx.mode !== "tui") return;
		prompting = false;
		setState(beforePrompt);
		beforePrompt = undefined;
	});
}
