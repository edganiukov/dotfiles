/**
 * Supervisor Extension
 *
 * Every session runs as a supervisor: it talks to the user, uses its own tools
 * for debugging, investigating, commands and small or medium edits, hands complex
 * work (multi-file changes, large research, independent parts that can run in
 * parallel) to workers through `delegate` and has their changes reviewed by a fresh
 * worker, and runs plain processes (dev servers, builds, log tails, polling, cron jobs) in
 * the background with `monitor`, whose stdout lines and exit wake it as
 * "monitor-event" messages.
 *
 * A worker is a separate `pi --mode rpc` process with the normal tools and none
 * of this conversation (unless forked). It runs in the background (up to
 * MAX_RUNNING at once) and its report arrives as a "worker-report" message that
 * starts a supervisor turn. `delegate` with a worker number steers it while it
 * runs or resumes it later: each worker keeps a session file in a temp dir and
 * its process exits after every run, so idle workers cost nothing. Without a UI
 * (print/json mode) pi would exit and kill them, so delegate waits instead.
 *
 * Workers and monitors live in a store on globalThis, so /reload, which loads a new
 * instance of this extension in the same process, hands them over: they keep running
 * and reach pi through whichever instance is current (Store.host), never through the
 * stale pi and ctx of the one that started them. Quit, /new, /resume and /fork stop them.
 *
 * /supervisor-settings turns supervisor mode off (plain pi: no delegate or
 * monitor) and picks the worker model and thinking level
 * (~/.pi/agent/supervisor.json). Running workers and monitors show below the
 * editor; alt+w lists them with live transcripts and log tails. alt+s turns supervisor
 * mode on or off for this session only; `pi --no-supervisor` starts one as plain pi.
 */

import { spawn } from "node:child_process";
import {
	closeSync,
	fstatSync,
	mkdtempSync,
	openSync,
	readFileSync,
	readSync,
	rmSync,
	writeFileSync,
	writeSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { basename, join } from "node:path";
import type { AssistantMessage } from "@earendil-works/pi-ai";
import {
	type ExtensionAPI,
	type ExtensionContext,
	getAgentDir,
	getMarkdownTheme,
	getSelectListTheme,
	getSettingsListTheme,
	type KeybindingsManager,
	SessionManager,
	type Theme,
	truncateHead,
} from "@earendil-works/pi-coding-agent";
import {
	Box,
	type Component,
	type Focusable,
	fuzzyFilter,
	Input,
	Markdown,
	matchesKey,
	SelectList,
	type SettingItem,
	SettingsList,
	stripTerminalSequences,
	type TUI,
	Text,
	truncateToWidth,
	wrapTextWithAnsi,
} from "@earendil-works/pi-tui";
import { Type } from "typebox";

// Set in the worker's environment so this extension stays out of its way.
const WORKER_ENV = "PI_SUPERVISOR_WORKER";
// CLI flag: this session runs as plain pi, whatever the saved setting.
const NO_SUPERVISOR = "no-supervisor";
// The supervisor does most work itself; only complex work goes to a worker.
const SUPERVISOR_ONLY_TOOLS = ["delegate", "monitor"];
const SUPERVISOR_TOOLS = ["read", "bash", "edit", "write", "grep", "find", "ls", ...SUPERVISOR_ONLY_TOOLS];
const THINKING_LEVELS = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];
const SAME = "same as supervisor";
const VIEW_SHORTCUT = "alt+w";
const MODE_SHORTCUT = "alt+s";
const WIDGET = "supervisor-workers";
// More running workers and monitors than this collapse into one summary line.
const WIDGET_MAX_LINES = 3;
const MAX_RUNS = 20;
const MAX_RUNNING = 4;
const REPORT = "worker-report";
const MONITOR_EVENT = "monitor-event";
// Every monitor message wakes the supervisor: batch lines and cap what one message carries.
const MONITOR_BATCH_MS = 1000;
const MONITOR_BATCH_LINES = 10;
const MONITOR_LINE_CHARS = 300;
const MONITOR_WAKE_MS = 10_000;
const MONITOR_MAX_EVENTS = 20;
// Reports stay in the supervisor's context for the rest of the session.
const REPORT_LIMITS = { maxBytes: 8 * 1024, maxLines: 200 };
// Extension dialogs in a worker would wait forever for an answer: we cancel them.
const DIALOGS = ["select", "confirm", "input", "editor"];
// Workers and monitors run unattended: an editor, pager or credential prompt would hang them.
// ssh fails instead of asking for a passphrase or host key (agent keys still work); a user's own GIT_SSH_COMMAND wins.
const UNATTENDED_ENV = {
	GIT_EDITOR: "true",
	GIT_TERMINAL_PROMPT: "0",
	GIT_PAGER: "cat",
	PAGER: "cat",
	GIT_SSH_COMMAND: process.env.GIT_SSH_COMMAND ?? "ssh -o BatchMode=yes",
};

const WORKER_PROMPT = `You are a worker agent. A supervisor delegated this task to you; you cannot ask the user or the supervisor questions. Other workers may be working in the same repository at the same time: only touch what your task is about, and do not commit, push, or change branches or the stash unless the task says so.
Do the task completely, then reply with a short report. First line: done, partial or blocked (done means the task is finished, not that nothing was found). Then: what changed (files and behaviour); the checks you ran with their results, and the ones you did not run; anything left unresolved. Verify what you changed before you report: run the tests, the build or the behaviour that covers it. Verification means a command you actually ran. No file dumps or long logs. Aim for 20 lines or fewer, but never drop a finding to fit.
For a review or research task, do not change files unless the task says so, and report findings instead of changes: each with its evidence (file and line), for a problem why it is wrong, and how sure you are; also say what you checked and found fine.
For monitoring or waiting tasks, keep checking with sensible pauses until the condition is met, it clearly fails, or the task's time limit passes, then report.
If the task is unclear or blocked, do not guess at risky changes: stop and explain what you need.
If the conversation contains the supervisor's earlier discussion, treat it as background: your assignment is the latest message.`;
// A forked conversation can end with the user's request that led to the delegate call:
// the worker must not take that for its assignment.
const FORK_PROMPT =
	"The conversation above is background from the supervisor. Your assignment (do this, nothing else):\n\n";

type RenderOptions = Parameters<Parameters<ExtensionAPI["registerMessageRenderer"]>[1]>[1];

interface ModelSettings {
	model?: string;
	thinking?: string;
}

interface Config {
	// false: supervisor mode is off (plain pi); absent: on.
	enabled?: boolean;
	worker?: ModelSettings;
}

type RunStatus = "running" | "done" | "failed" | "aborted";

// delegate's tool result details.
interface StartDetails {
	id: number;
	worker: string;
	action: "started" | "forked" | "steered" | "resumed";
}

// Details of a worker-report message, for its renderer.
interface ReportDetails extends StartDetails {
	// Resumed from the live view.
	byUser?: boolean;
	status: RunStatus;
	turns: number;
	cost: number;
	// The run's time in ms; absent in reports from older versions.
	duration?: number;
	report: string;
}

// One transcript item: a message from the supervisor or the user (task, steer or resume),
// assistant text (error = failed turn), a tool call or a tool result.
interface Entry {
	kind: "prompt" | "text" | "call" | "result";
	text: string;
	tool?: string;
	error?: boolean;
	// A prompt typed in the live view.
	user?: boolean;
}

// What workers and monitors share, for the widget, the list and the live views.
interface Item {
	id: number;
	start: number;
	end?: number;
	// byUser: stopped from the list or a live view.
	stop?: (byUser?: boolean) => void;
}

// In-memory record of one worker, for the widget, the live view, steering and resuming.
// task is the latest prompt; turns and cost add up over all its runs; start/end are the latest run's.
interface WorkerRun extends Item {
	task: string;
	worker: string;
	// --model/--thinking, reused on resume.
	args: string[];
	session: string;
	turns: number;
	cost: number;
	status: RunStatus;
	transcript: Entry[];
	streaming: string;
	// Messages typed in the live view that the worker has not seen yet.
	pending: string[];
	activity?: string;
	// False when the worker can no longer take messages (it is finishing).
	steer?: (message: string) => boolean;
}

// In-memory record of one background process started by monitor.
interface MonitorRun extends Item {
	command: string;
	pid: number;
	log: string;
	status: "running" | "exited" | "stopped";
	code?: number | null;
	// Cron monitors: the schedule and when it runs next.
	cron?: string;
	next?: number;
	// Sends events held back while the supervisor was busy.
	wake?: () => void;
}

// monitor's tool result details.
interface MonitorStartDetails {
	id: number;
	summary: string;
}

// Details of a monitor-event message, for its renderer.
interface MonitorEventDetails {
	id: number;
	header: string;
	text: string;
}

// How running workers and monitors reach pi: through the current instance, since the one that
// started them may have been reloaded (its pi and ctx are stale then).
interface Host {
	wake(customType: string, content: string, details: object): void;
	appendUsage(message: AssistantMessage): void;
	render(): void;
	// Widget, running-worker count and repaint, once a worker or monitor ends.
	update(): void;
	busy(): boolean;
}

// This process's workers and monitors (see the header): a /reload hands the store to the new
// instance; any other shutdown stops them and drops it.
interface Store {
	// Bump STORE_VERSION when Store, Host, WorkerRun or MonitorRun change shape.
	version: number;
	runs: WorkerRun[];
	runCount: number;
	monitors: MonitorRun[];
	monitorCount: number;
	sessionDir?: string;
	// Supervisor mode chosen with MODE_SHORTCUT for this session; unset, the flag and saved setting decide.
	mode?: boolean;
	// Set from session_start to session_shutdown.
	host?: Host;
	// Reports, monitor events and usage that came during a reload, for the next host.
	queued: ((host: Host) => void)[];
	// Stops every running worker and monitor: the one member every version must keep.
	stop(): void;
}

const STORE = Symbol.for("pi-supervisor");
const STORE_VERSION = 1;

const STATUS_COLOR = { running: "accent", done: "success", failed: "error", aborted: "warning" } as const;

const isMonitor = (item: WorkerRun | MonitorRun): item is MonitorRun => "command" in item;
const isRunning = (item: { status: string }) => item.status === "running";
const firstLine = (text: string) => clean(text).trim().split("\n")[0] ?? "";
const plural = (count: number, word: string) => `${count} ${word}${count === 1 ? "" : "s"}`;
const usage = (run: { turns: number; cost: number }) => [`${run.turns} turns`, `$${run.cost.toFixed(3)}`];

function statusColor(item: WorkerRun | MonitorRun) {
	if (!isMonitor(item)) return STATUS_COLOR[item.status];
	if (item.status === "running") return "accent";
	return item.status === "stopped" ? "warning" : item.code === 0 ? "success" : "error";
}

const monitorName = (mon: MonitorRun) => `${mon.cron ? "cron" : "monitor"} #${mon.id}`;
// Cron monitors show their schedule and next run instead of the elapsed time.
const monitorInfo = (mon: MonitorRun) =>
	[mon.cron ?? elapsed(mon), mon.cron && isRunning(mon) && `next ${clock(mon.next ?? 0)}`, firstLine(mon.command)]
		.filter(Boolean)
		.join(" · ");

// HH:MM, with the date when it is not today.
function clock(time: number): string {
	const date = new Date(time);
	const hm = date.toTimeString().slice(0, 5);
	return date.toDateString() === new Date().toDateString() ? hm : `${date.toDateString().slice(0, 10)} ${hm}`;
}

function elapsed(run: { start: number; end?: number }): string {
	const seconds = Math.round(((run.end ?? Date.now()) - run.start) / 1000);
	const minutes = Math.floor(seconds / 60);
	const pad = (n: number) => String(n).padStart(2, "0");
	if (seconds < 60) return `${seconds}s`;
	return minutes < 60 ? `${minutes}m${pad(seconds % 60)}s` : `${Math.floor(minutes / 60)}h${pad(minutes % 60)}m`;
}

const CRON_RANGES = [[0, 59], [0, 23], [1, 31], [1, 12], [0, 7]];

// A 5-field cron expression: allowed values per field, and whether day-of-month and
// day-of-week are restricted (when both are, a day matches if either does).
type Cron = ReturnType<typeof parseCron>;
function parseCron(expr: string) {
	const parts = expr.trim().split(/\s+/);
	const invalid = () => new Error(`Invalid cron expression "${expr}" (minute hour day-of-month month day-of-week)`);
	if (parts.length !== 5) throw invalid();
	const fields = parts.map((part, index) => {
		const [min, max] = CRON_RANGES[index];
		const values = new Set<number>();
		for (const item of part.split(",")) {
			const match = /^(?:\*|(\d+)(?:-(\d+))?)(?:\/(\d+))?$/.exec(item);
			if (!match) throw invalid();
			const [, a, b, step = "1"] = match;
			const lo = a === undefined ? min : Number(a);
			// `5/15` runs from 5 to the end of the range, as in Vixie cron.
			const hi = a === undefined || (b === undefined && match[3]) ? max : Number(b ?? a);
			if (lo < min || hi > max || lo > hi || Number(step) < 1) throw invalid();
			for (let value = lo; value <= hi; value += Number(step)) values.add(index === 4 && value === 7 ? 0 : value);
		}
		return values;
	});
	return { fields, dom: !parts[2].startsWith("*"), dow: !parts[4].startsWith("*") };
}

// The first matching minute (local time) after `after`.
function nextRun(cron: Cron, after: number): number {
	const [minutes, hours, days, months, weekdays] = cron.fields;
	const date = new Date(after);
	date.setSeconds(60, 0);
	while (date.getTime() < after + 5 * 366 * 86_400_000) {
		const dom = days.has(date.getDate());
		const dow = weekdays.has(date.getDay());
		if (!months.has(date.getMonth() + 1)) date.setMonth(date.getMonth() + 1, 1), date.setHours(0, 0);
		else if (!(cron.dom && cron.dow ? dom || dow : dom && dow)) date.setDate(date.getDate() + 1), date.setHours(0, 0);
		else if (!hours.has(date.getHours())) date.setHours(date.getHours() + 1, 0);
		else if (!minutes.has(date.getMinutes())) date.setMinutes(date.getMinutes() + 1);
		else return date.getTime();
	}
	throw new Error("Cron expression never matches");
}

// The last `bytes` of a file after offset `start`, from the first full line on; "" if unreadable.
function readTail(path: string, bytes: number, start = 0): string {
	try {
		const fd = openSync(path, "r");
		try {
			const size = fstatSync(fd).size;
			const from = Math.max(start, size - bytes);
			const buffer = Buffer.alloc(Math.max(0, size - from));
			readSync(fd, buffer, 0, buffer.length, from);
			const text = buffer.toString("utf8");
			return from > start ? text.slice(text.indexOf("\n") + 1) : text;
		} finally {
			closeSync(fd);
		}
	} catch {
		return "";
	}
}

// PI_SUPERVISOR_CONFIG overrides the path (e.g. for tests).
const configPath = () => process.env.PI_SUPERVISOR_CONFIG || join(getAgentDir(), "supervisor.json");

function loadConfig(): Config {
	try {
		return JSON.parse(readFileSync(configPath(), "utf8"));
	} catch {
		return {};
	}
}

// JSON.stringify drops undefined, so clearing a field removes it from the file.
const saveConfig = (config: Config) => writeFileSync(configPath(), `${JSON.stringify(config, null, 2)}\n`);

function saveSetting(key: keyof ModelSettings, value: string | undefined) {
	const config = loadConfig();
	config.worker = { ...config.worker, [key]: value };
	saveConfig(config);
}

const modelName = (model: { provider: string; id: string }) => `${model.provider}/${model.id}`;

// Compiled pi is its own executable; under node or bun, rerun the CLI script.
function piCommand(args: string[]): [string, string[]] {
	const runtime = /^(node|bun)(\.exe)?$/.test(basename(process.execPath));
	return runtime ? [process.execPath, [process.argv[1], ...args]] : [process.execPath, args];
}

const textOf = (content: { type: string; text?: string }[]) =>
	content.flatMap((part) => (part.type === "text" ? [part.text ?? ""] : [])).join("\n");

const assistantText = (message: AssistantMessage) => textOf(message.content).trim();

// Worker output ends up in our own UI: drop escape sequences and control characters.
function clean(text: string): string {
	return stripTerminalSequences(text)
		.replace(/\t/g, "    ")
		.replace(/[\x00-\x08\x0b-\x1f\x7f]/g, "");
}

// A tool call in one line, like pi's tool rows: `$ command`, `read path`, `grep /pattern/ in path`.
function callPreview(name: string, args: any): string {
	const path = args?.path ?? ".";
	const lines = typeof args?.content === "string" ? ` (${plural(args.content.replace(/\n$/, "").split("\n").length, "line")})` : "";
	const shown: Record<string, string> = {
		bash: `$ ${args?.command}`,
		read: `read ${path}`,
		edit: `edit ${path}`,
		write: `write ${path}${lines}`,
		grep: `grep /${args?.pattern}/ in ${path}`,
		find: `find ${args?.pattern} in ${path}`,
		ls: `ls ${path}`,
	};
	const text = Object.hasOwn(shown, name) ? shown[name] : `${name} ${JSON.stringify(args ?? {})}`;
	return clean(text).replace(/\s+/g, " ").slice(0, 200);
}

function resultPreview(result: any): string {
	const text = clean(textOf(result?.content ?? [])).trim();
	const kept = text.split("\n").slice(0, 12).join("\n").slice(0, 1500);
	return kept.length < text.length ? `${kept}\n…` : kept;
}

// The first 8 lines of a message with an expand hint, unless expanded.
function collapse(text: string, options: RenderOptions, theme: Theme): string {
	const lines = text.split("\n");
	if (options.expanded || lines.length <= 8) return text;
	const more = theme.fg("dim", `… ${lines.length - 8} more lines`);
	return `${lines.slice(0, 8).join("\n")}\n${more} (${options.keyHint("app.tools.expand", "to expand")})`;
}

// Thrown tool errors arrive with empty details: show their text.
function errorResult(result: { content: { type: string; text?: string }[] }, theme: Theme) {
	return new Text(theme.fg("error", result.content[0]?.type === "text" ? (result.content[0].text ?? "") : ""), 0, 0);
}

// Rows of a full-screen overlay, with an input line above the hint if given; every line is
// padded so it fully covers the chat underneath.
function overlay(theme: Theme, width: number, header: string, body: string[], page: number, hint: string, input?: string) {
	const rule = theme.fg("border", "─".repeat(Math.max(1, width - 2)));
	const padding = Array<string>(Math.max(0, page - body.length)).fill("");
	const editor = input === undefined ? [] : [input, rule];
	return [header, rule, ...body, ...padding, rule, ...editor, theme.fg("dim", hint)].map((line) =>
		truncateToWidth(` ${line}`, width, "…", true),
	);
}

const pageSize = (tui: TUI) => Math.max(5, tui.terminal.rows) - 4;

// SettingsList submenu: a list with type-to-filter, since there are ~50 models.
function picker(
	theme: Theme,
	keybindings: KeybindingsManager,
	title: string,
	options: string[],
	current: string,
	done: (value?: string) => void,
): Component {
	const listKeys = ["up", "down", "pageUp", "pageDown", "confirm", "cancel"].map((key) => `tui.select.${key}`);
	const search = new Input();
	const build = (query: string) => {
		const shown = fuzzyFilter(options, query, (option) => option);
		const list = new SelectList(
			shown.map((value) => ({ value, label: value })),
			10,
			getSelectListTheme(),
		);
		list.setSelectedIndex(query ? 0 : Math.max(0, shown.indexOf(current)));
		list.onSelect = (item) => done(item.value);
		list.onCancel = () => done();
		return list;
	};
	let list = build("");
	return {
		render: (width) => [
			truncateToWidth(theme.fg("accent", title), width),
			...search.render(width),
			...list.render(width),
			truncateToWidth(theme.fg("dim", "type to search · enter select · esc back"), width),
		],
		invalidate() {},
		handleInput(data) {
			if (listKeys.some((key) => keybindings.matches(data, key as any))) {
				list.handleInput(data);
			} else {
				search.handleInput(data);
				list = build(search.getValue());
			}
		},
	};
}

// Live view content: a monitor's log tail (stdout and stderr).
function monitorView(theme: Theme, mon: MonitorRun) {
	return {
		header: () =>
			[
				theme.fg("accent", theme.bold(monitorName(mon))),
				theme.fg(statusColor(mon), mon.status === "exited" ? `exited ${mon.code}` : mon.status),
				elapsed(mon),
				`pid ${mon.pid}`,
				firstLine(mon.command),
			].join(theme.fg("dim", " · ")),
		body: (width: number) =>
			clean(readTail(mon.log, 64 * 1024))
				.replace(/\n$/, "")
				.split("\n")
				.flatMap((line) => (line ? wrapTextWithAnsi(line, width) : [""])),
	};
}

// Live view content: a worker's transcript, styled like pi's chat.
function workerView(theme: Theme, run: WorkerRun) {
	let cache = new WeakMap<Entry, { width: number; lines: string[] }>();
	const wrap = (text: string, columns: number) => (text ? wrapTextWithAnsi(text, Math.max(1, columns)) : []);
	const markdown = (text: string, width: number) => new Markdown(text, 0, 0, getMarkdownTheme()).render(width);

	const entryLines = (entry: Entry, width: number): string[] => {
		const cached = cache.get(entry);
		if (cached?.width === width) return cached.lines;
		let lines: string[];
		if (entry.kind === "prompt") {
			const label = theme.fg("accent", theme.bold(entry.user ? "You" : "Supervisor"));
			lines = ["", label, ...wrap(entry.text, width - 2), ""].map((line) =>
				theme.bg("userMessageBg", truncateToWidth(` ${line}`, width, "", true)),
			);
			lines.push("");
		} else if (entry.kind === "call") {
			// The text starts with the tool name (bash: `$ command`, all in the title colour).
			const title = entry.tool === "bash" ? entry.text : (entry.tool ?? "");
			lines = wrap(theme.fg("toolTitle", theme.bold(title)) + theme.fg("accent", entry.text.slice(title.length)), width);
		} else if (entry.kind === "result") {
			const color = entry.error ? "error" : "toolOutput";
			lines = [...wrap(entry.text, width - 2).map((line) => theme.fg(color, `  ${line}`)), ""];
		} else if (entry.error) {
			lines = [...wrap(entry.text, width).map((line) => theme.fg("error", line)), ""];
		} else {
			lines = [...markdown(entry.text, width), ""];
		}
		cache.set(entry, { width, lines });
		return lines;
	};

	return {
		header: () =>
			[
				theme.fg("accent", theme.bold(`worker #${run.id}`)),
				run.worker,
				theme.fg(STATUS_COLOR[run.status], run.status),
				...usage(run),
				elapsed(run),
			].join(theme.fg("dim", " · ")),
		body: (width: number) => [
			...run.transcript.flatMap((entry) => entryLines(entry, width)),
			...(run.streaming ? markdown(clean(run.streaming), width) : []),
			...run.pending.flatMap((text) => wrap(theme.fg("muted", `You (queued): ${text}`), width)),
		],
		invalidate: () => {
			cache = new WeakMap();
		},
	};
}

// Full-screen scrollable view that follows the end of the body; leaving it leaves the
// worker or monitor alone, ctrl+x (or x for a monitor) stops it. A worker's view has an input
// line: `send` steers or resumes the worker with the text and returns why it refused.
function liveView(
	tui: TUI,
	theme: Theme,
	keybindings: KeybindingsManager,
	back: () => void,
	item: WorkerRun | MonitorRun,
	send: (text: string) => string | undefined,
): Component & Focusable {
	const view: { header(): string; body(width: number): string[]; invalidate?(): void } = isMonitor(item)
		? monitorView(theme, item)
		: workerView(theme, item);
	const input = isMonitor(item) ? undefined : new Input();
	let error: string | undefined;
	let top = 0;
	let follow = true;
	let page = 1;
	let maxTop = 0;

	if (input) {
		input.onSubmit = (value) => {
			if (!value.trim()) return;
			error = send(value.trim());
			if (!error) input.setValue("");
			follow = true;
		};
	}

	const scroll = (delta: number) => {
		top = Math.max(0, Math.min(maxTop, (follow ? maxTop : top) + delta));
		follow = top >= maxTop;
	};

	return {
		// PageUp/PageDown scroll this view instead of the fullscreen transcript.
		capturesViewportInput: true,
		// The input line shows the cursor.
		get focused() {
			return input?.focused ?? false;
		},
		set focused(value: boolean) {
			if (input) input.focused = value;
		},
		render(width: number) {
			const body = view.body(Math.max(1, width - 2));
			page = pageSize(tui) - (input ? 2 : 0);
			maxTop = Math.max(0, body.length - page);
			top = follow ? maxTop : Math.min(top, maxTop);
			const keys = !input ? "x stop monitor" : isRunning(item) ? "enter steer · ctrl+x stop worker" : "enter resume";
			const hint = error
				? theme.fg("error", error)
				: `↑↓ scroll · pgup/pgdn page · ${keys} · esc back · ${follow ? "following" : "scrolled"}`;
			const line = input?.render(Math.max(1, width - 2))[0];
			return overlay(theme, width, view.header(), body.slice(top, top + page), page, hint, line);
		},
		handleInput(data: string) {
			error = undefined;
			if (keybindings.matches(data, "tui.select.cancel")) return back();
			if (matchesKey(data, "ctrl+x") || (!input && data === "x")) isRunning(item) && item.stop?.(true);
			else if (keybindings.matches(data, "tui.select.up")) scroll(-1);
			else if (keybindings.matches(data, "tui.select.down")) scroll(1);
			else if (keybindings.matches(data, "tui.select.pageUp")) scroll(-page);
			else if (keybindings.matches(data, "tui.select.pageDown")) scroll(page);
			else if (input) input.handleInput(data);
			else return;
			tui.requestRender();
		},
		invalidate() {
			view.invalidate?.();
		},
	};
}

// The store left by the instance before a /reload, or a new one. A store of another version
// cannot be taken over: its workers and monitors stop, as they did before reloads kept them.
function takeStore(): Store {
	const found = (globalThis as any)[STORE];
	if (found?.version === STORE_VERSION) return found;
	if (typeof found?.stop === "function") found.stop();
	const store: Store = {
		version: STORE_VERSION,
		runs: [],
		runCount: 0,
		monitors: [],
		monitorCount: 0,
		queued: [],
		stop: () => [...store.runs, ...store.monitors].forEach((item) => isRunning(item) && item.stop?.()),
	};
	(globalThis as any)[STORE] = store;
	return store;
}

export default function (pi: ExtensionAPI) {
	// Registered in workers too, so pi never rejects the flag as unknown.
	pi.registerFlag(NO_SUPERVISOR, { description: "Run this session without supervisor mode", type: "boolean", default: false });
	if (process.env[WORKER_ENV]) return;

	const store = takeStore();
	const { runs, monitors } = store;
	// Monitor events wait while the supervisor runs, then go out as one message per monitor.
	let busy = false;
	// Repaints the widget so elapsed times move while nothing else renders.
	let widgetTimer: NodeJS.Timeout | undefined;
	// This instance's pi and ctx are stale after shutdown.
	let shutdown = false;
	// Captured by the widget factory (set when a run starts) to repaint on worker progress.
	let liveTui: TUI | undefined;

	// pimux's Pi extension keeps the pane busy while workers run; monitors (e.g. a dev server) do not count.
	let runningWorkers = 0;
	function emitWorkers() {
		const running = runs.filter(isRunning).length;
		if (shutdown || running === runningWorkers) return;
		runningWorkers = running;
		pi.events.emit("supervisor:workers", { running });
	}

	// Every report and monitor event wakes the supervisor; while it is busy they queue as follow-ups.
	function wakeSupervisor(customType: string, content: string, details: object) {
		if (shutdown) return;
		pi.sendMessage({ customType, content, display: true, details }, { deliverAs: "followUp", triggerTurn: true });
	}

	// For workers and monitors: runs `action` with the current instance, or during a reload with the next.
	function withHost(action: (host: Host) => void) {
		if (store.host) action(store.host);
		else store.queued.push(action);
	}

	// Drops the oldest finished item past MAX_RUNS: running ones must stay visible and stoppable.
	function prune(list: (WorkerRun | MonitorRun)[]) {
		const old = list.findIndex((item) => !isRunning(item));
		if (list.length > MAX_RUNS && old >= 0) list.splice(old, 1);
	}

	// Worker sessions only need to live as long as this pi process.
	function workerSessionDir() {
		if (!store.sessionDir) {
			const dir = mkdtempSync(join(tmpdir(), "pi-supervisor-"));
			process.once("exit", () => rmSync(dir, { recursive: true, force: true }));
			store.sessionDir = dir;
		}
		return store.sessionDir;
	}

	function workerSettings(ctx: ExtensionContext) {
		const { worker = {} } = loadConfig();
		const model = worker.model ?? (ctx.model ? modelName(ctx.model) : undefined);
		return { model, thinking: worker.thinking ?? pi.getThinkingLevel() };
	}

	function widgetLines(theme: Theme, width: number): string[] {
		const workers = runs.filter(isRunning);
		const mons = monitors.filter(isRunning);
		const hint = `${VIEW_SHORTCUT} workers`;
		const line = (mark: string, text: string) =>
			truncateToWidth(` ${theme.fg("accent", mark)} ${theme.fg("muted", text)}`, width);
		// Many at once: one summary line keeps the editor area small.
		if (workers.length + mons.length > WIDGET_MAX_LINES) {
			const counts = [workers.length && plural(workers.length, "worker"), mons.length && plural(mons.length, "monitor")];
			return [line("●", `${counts.filter(Boolean).join(" · ")} running · ${hint}`)];
		}
		if (!workers.length && !mons.length) return [];
		return [
			...workers.map((run) => {
				const parts = [`worker #${run.id}`, run.worker, ...usage(run), elapsed(run), run.activity && `→ ${run.activity}`];
				return line("●", parts.filter(Boolean).join(" · "));
			}),
			...mons.map((mon) => line(mon.cron ? "◷" : "◆", `${monitorName(mon)} · ${monitorInfo(mon)}`)),
			truncateToWidth(theme.fg("dim", `   ${hint}`), width),
		];
	}

	function showWidget(ctx: ExtensionContext) {
		// ctx is stale after shutdown (using it throws).
		if (shutdown || ctx.mode !== "tui") return;
		clearInterval(widgetTimer);
		widgetTimer = undefined;
		if (![...runs, ...monitors].some(isRunning)) {
			ctx.ui.setWidget(WIDGET, undefined);
			return;
		}
		widgetTimer = setInterval(() => liveTui?.requestRender(), 1000);
		widgetTimer.unref();
		ctx.ui.setWidget(
			WIDGET,
			(tui, theme) => {
				liveTui = tui;
				return { render: (width: number) => widgetLines(theme, width), invalidate() {} };
			},
			{ placement: "belowEditor" },
		);
	}

	// Full-screen list of this session's workers and monitors, newest first; Enter opens the selected one's live view.
	function workerList(
		ctx: ExtensionContext,
		tui: TUI,
		theme: Theme,
		keybindings: KeybindingsManager,
		done: () => void,
	): Component & Focusable & { dispose(): void } {
		// Reversed first so items started in the same millisecond still list newest first.
		const shown = () => [...runs, ...monitors].reverse().sort((a, b) => b.start - a.start);
		let selected = shown().find(isRunning) ?? shown()[0];
		let view: (Component & Focusable) | undefined;
		let focused = false;
		let top = 0;
		// Keep elapsed times (and monitor log tails) moving while nothing else renders.
		const timer = setInterval(() => [...runs, ...monitors].some(isRunning) && tui.requestRender(), 1000);

		const move = (delta: number) => {
			const list = shown();
			const index = selected ? list.indexOf(selected) : -1;
			selected = list[Math.max(0, Math.min(list.length - 1, index + delta))] ?? selected;
		};

		const row = (item: WorkerRun | MonitorRun, width: number) => {
			const current = item === selected;
			const [name, stats]: [string, (string | false)[]] = isMonitor(item)
				? [monitorName(item), [item.status === "exited" && `code ${item.code}`, monitorInfo(item)]]
				: [`#${item.id}`, [item.worker, ...usage(item), elapsed(item), firstLine(item.task)]];
			const text = stats.filter(Boolean).join(" · ");
			const line = [
				current ? theme.fg("accent", "→") : " ",
				theme.fg(statusColor(item), item.status.padEnd(7)),
				current ? theme.fg("accent", theme.bold(name)) : name,
				current ? text : theme.fg("muted", text),
			].join(" ");
			return truncateToWidth(line, width);
		};

		return {
			capturesViewportInput: true,
			get focused() {
				return focused;
			},
			set focused(value: boolean) {
				focused = value;
				if (view) view.focused = value;
			},
			render(width: number) {
				if (view) return view.render(width);
				const list = shown();
				// Old runs get pruned (MAX_RUNS); fall back to the newest.
				if (!selected || !list.includes(selected)) selected = list[0];
				const page = pageSize(tui);
				const index = selected ? list.indexOf(selected) : 0;
				top = Math.max(0, index - page + 1, Math.min(top, index));
				const visible = list.slice(top, top + page).map((item) => row(item, Math.max(1, width - 2)));
				const title = theme.fg("accent", theme.bold("Workers & monitors"));
				return overlay(theme, width, title, visible, page, "↑↓ select · enter view · x stop · esc close");
			},
			handleInput(data: string) {
				if (view) return view.handleInput?.(data);
				if (keybindings.matches(data, "tui.select.cancel")) return done();
				if (keybindings.matches(data, "tui.select.up")) move(-1);
				else if (keybindings.matches(data, "tui.select.down")) move(1);
				else if (keybindings.matches(data, "tui.select.confirm") && selected) {
					const item = selected;
					view = liveView(tui, theme, keybindings, () => {
						view = undefined;
						tui.requestRender();
					}, item, (text) => userMessage(ctx, item as WorkerRun, text));
					view.focused = focused;
				} else if (data === "x" && selected && isRunning(selected)) selected.stop?.(true);
				else return;
				tui.requestRender();
			},
			invalidate() {
				view?.invalidate();
			},
			dispose() {
				clearInterval(timer);
			},
		};
	}

	const supervising = () => store.mode ?? (!pi.getFlag(NO_SUPERVISOR) && loadConfig().enabled !== false);

	// Supervisor mode activates SUPERVISOR_TOOLS on top of the active tools; off, it removes only delegate and monitor.
	// Workers and monitors already running keep going either way.
	function applyMode() {
		const on = supervising();
		const active = pi.getActiveTools();
		if (on) pi.setActiveTools([...new Set([...active, ...SUPERVISOR_TOOLS])]);
		else pi.setActiveTools(active.filter((name) => !SUPERVISOR_ONLY_TOOLS.includes(name)));
	}

	pi.on("session_start", async (_event, ctx) => {
		applyMode();
		// Workers and monitors (also those from before a /reload) reach pi through this instance now.
		const host: Host = {
			wake: wakeSupervisor,
			appendUsage: (message) =>
				pi.appendUsage({ kind: "subagent", provider: message.provider, model: message.model, usage: message.usage, note: "worker" }),
			render: () => liveTui?.requestRender(),
			update() {
				showWidget(ctx);
				emitWorkers();
				liveTui?.requestRender();
			},
			busy: () => busy,
		};
		store.host = host;
		for (const action of store.queued.splice(0)) action(host);
		host.update();
	});

	pi.on("agent_start", () => {
		busy = true;
	});

	pi.on("agent_settled", () => {
		busy = false;
		for (const mon of monitors) mon.wake?.();
	});

	// /new, /resume, /fork and /clone shut this session down, which stops every running worker
	// and monitor: ask first. Quit has no hook that can cancel it; /reload keeps them running.
	async function confirmStop(ctx: ExtensionContext) {
		const workers = runs.filter(isRunning).length;
		const mons = monitors.filter(isRunning).length;
		if (!ctx.hasUI || !(workers || mons)) return;
		const counts = [workers && plural(workers, "worker"), mons && plural(mons, "monitor")].filter(Boolean).join(" and ");
		const one = workers + mons === 1;
		const ok = await ctx.ui.confirm(`${counts} ${one ? "is" : "are"} running`, `Stop ${one ? "it" : "them"} and continue?`);
		if (!ok) return { cancel: true };
	}
	pi.on("session_before_switch", (_event, ctx) => confirmStop(ctx));
	pi.on("session_before_fork", (_event, ctx) => confirmStop(ctx));

	pi.on("session_shutdown", (event) => {
		shutdown = true;
		clearInterval(widgetTimer);
		store.host = undefined;
		// The reloaded instance takes the store over.
		if (event.reason === "reload") return;
		delete (globalThis as any)[STORE];
		store.stop();
	});

	pi.registerShortcut(VIEW_SHORTCUT, {
		description: "List delegate workers and monitors, with live transcripts and log tails",
		handler: async (ctx) => {
			if (!runs.length && !monitors.length) {
				ctx.ui.notify("No workers or monitors have run in this session yet", "info");
				return;
			}
			await ctx.ui.custom<void>(
				(tui, theme, keybindings, done) => workerList(ctx, tui, theme, keybindings, done),
				{ overlay: true, overlayOptions: { width: "100%", maxHeight: "100%", row: 0, col: 0 } },
			);
		},
	});

	pi.registerShortcut(MODE_SHORTCUT, {
		description: "Turn supervisor mode on or off for this session",
		handler: (ctx) => {
			store.mode = !supervising();
			applyMode();
			ctx.ui.notify(`Supervisor mode ${store.mode ? "on" : "off (plain pi)"} for this session`, "info");
		},
	});

	pi.registerCommand("supervisor-settings", {
		description: "Turn supervisor mode on or off; choose the worker model and thinking level",
		handler: async (_args, ctx) => {
			if (ctx.mode !== "tui") {
				ctx.ui.notify("/supervisor-settings requires the TUI", "error");
				return;
			}
			const models = (
				ctx.scopedModels.length ? ctx.scopedModels.map((scoped) => scoped.model) : ctx.modelRegistry.getAvailable()
			).map(modelName);
			const { worker = {} } = loadConfig();

			await ctx.ui.custom<void>((tui, theme, keybindings, done) => {
				const item = (id: string, label: string, description: string, currentValue: string, options: string[]): SettingItem => ({
					id,
					label,
					description,
					currentValue,
					submenu: (current, close) => picker(theme, keybindings, label, options, current, close),
				});
				const items = [
					{
						id: "enabled",
						label: "Supervisor mode",
						description: "Off: plain pi (no delegate or monitor); running workers keep going. Used now and saved as the default for new sessions",
						currentValue: loadConfig().enabled === false ? "off" : "on",
						values: ["on", "off"],
					},
					item("worker-model", "Worker model", "Model of the pi process started by delegate", worker.model ?? SAME, [SAME, ...models]),
					item(
						"worker-thinking",
						"Worker thinking",
						"Thinking level of the pi process started by delegate",
						worker.thinking ?? SAME,
						[SAME, ...THINKING_LEVELS],
					),
				];

				const change = (id: string, value: string) => {
					if (id === "enabled") {
						saveConfig({ ...loadConfig(), enabled: value === "off" ? false : undefined });
						// The newer choice wins over an earlier MODE_SHORTCUT.
						store.mode = undefined;
						applyMode();
						if (pi.getFlag(NO_SUPERVISOR)) ctx.ui.notify(`Saved; --${NO_SUPERVISOR} keeps this session in plain pi`, "info");
					} else {
						saveSetting(id === "worker-model" ? "model" : "thinking", value === SAME ? undefined : value);
					}
					tui.requestRender();
				};

				const list = new SettingsList(
					items,
					items.length,
					getSettingsListTheme(),
					(id, value) => {
						try {
							change(id, value);
						} catch (error) {
							ctx.ui.notify(String(error), "error");
						}
					},
					() => done(),
				);
				return {
					// Let PageUp/PageDown page the lists instead of scrolling the fullscreen transcript.
					capturesViewportInput: true,
					render: (width: number) => [
						truncateToWidth(theme.fg("accent", theme.bold("Supervisor settings")), width),
						"",
						...list.render(width),
					],
					invalidate: () => list.invalidate(),
					handleInput(data: string) {
						list.handleInput(data);
						tui.requestRender();
					},
				};
			});
		},
	});

	// Caps a report for the supervisor's context; the full text goes to a temp file it can read.
	function capReport(run: WorkerRun, report: string): string {
		const cut = truncateHead(report, REPORT_LIMITS);
		if (!cut.truncated) return report;
		const path = join(tmpdir(), `pi-worker-${run.id}-${Date.now()}.md`);
		writeFileSync(path, report);
		return `${cut.content}\n\n[Report truncated; full report: ${path}]`;
	}

	// Adds a new worker to the list (without starting it).
	function newRun(task: string, model: string, thinking: string): WorkerRun {
		const id = ++store.runCount;
		const run: WorkerRun = {
			id,
			task,
			worker: `${model}:${thinking}`,
			args: ["--model", model, "--thinking", thinking],
			// pi creates the file on the first run; later runs resume it.
			session: join(workerSessionDir(), `worker-${id}.jsonl`),
			turns: 0,
			cost: 0,
			status: "running",
			start: Date.now(),
			transcript: [],
			streaming: "",
			pending: [],
		};
		runs.push(run);
		prune(runs);
		return run;
	}

	// A forked worker's session: the supervisor's conversation without its system messages
	// (the worker would inherit the supervisor's prompt and tools) and without the in-flight
	// delegate call, which has no result yet.
	function forkSession(ctx: ExtensionContext, toolCallId: string): string {
		const session = SessionManager.create(ctx.cwd, workerSessionDir());
		for (const message of ctx.sessionManager.buildSessionProjection().messages) {
			if (message.role === "assistant" && message.content.some((part) => part.type === "toolCall" && part.id === toolCallId)) break;
			if (message.role === "compactionSummary" || message.role === "branchSummary") {
				session.appendMessage({ role: "user", content: message.summary, timestamp: message.timestamp });
			} else if (message.role === "custom") {
				session.appendCustomMessageEntry(message.customType, message.content, message.display, message.details);
			} else if (message.role !== "system") {
				session.appendMessage(message);
			}
		}
		return session.getSessionFile() as string;
	}

	// Runs `task` (sent as `prompt`) in a worker process on the run's session; resolves
	// with the capped report once the run settles and the process exits.
	function runWorker(ctx: ExtensionContext, run: WorkerRun, task: string, prompt = task): Promise<string> {
		let last: AssistantMessage | undefined;
		let stderr = "";
		let aborted = false;
		let settled = false;

		Object.assign(run, { task, status: "running", start: Date.now(), end: undefined, activity: undefined, pending: [] });
		showWidget(ctx);
		emitWorkers();

		const env: NodeJS.ProcessEnv = { ...process.env, ...UNATTENDED_ENV, [WORKER_ENV]: "1" };
		// pimux's Pi extension would otherwise publish the worker's state to the supervisor's pane.
		delete env.TMUX;
		delete env.TMUX_PANE;

		const [command, args] = piCommand([
			"--mode", "rpc",
			...run.args,
			"--append-system-prompt", WORKER_PROMPT,
			"--session", run.session,
		]);
		// detached: its own session, out of the terminal's process group (no terminal signals or prompts).
		const proc = spawn(command, args, { cwd: ctx.cwd, env, detached: true, stdio: ["pipe", "pipe", "pipe"] });
		// Signals the worker's whole process group, or just the worker if that fails; not once it
		// has exited, when its pid may belong to another process.
		const kill = (signal: NodeJS.Signals) => {
			if (!proc.pid || proc.exitCode !== null || proc.signalCode !== null) return;
			try {
				process.kill(-proc.pid, signal);
			} catch {
				proc.kill(signal);
			}
		};
		const send = (record: object) => proc.stdin.writable && proc.stdin.write(`${JSON.stringify(record)}\n`);

		const handleLine = (line: string) => {
			let event: any;
			try {
				event = JSON.parse(line);
			} catch {
				return;
			}
			if (event.type === "response") {
				if (!event.success) stderr += `${event.error}\n`;
				// A rejected prompt starts no run, so no agent_settled would come.
				if (event.command === "prompt" && !event.success) proc.stdin.end();
				// Neither does a consumed one, unless what consumed it started a run itself: ask.
				if (event.command === "prompt" && event.data?.disposition === "handled") send({ type: "get_state" });
				if (event.command === "get_state" && !event.data?.isStreaming && !settled) {
					stderr += "The worker's pi consumed the task (a slash command or an extension's input handler) without starting a run, so nothing ran.\n";
					proc.stdin.end();
				}
				return;
			}
			if (event.type === "extension_ui_request" && DIALOGS.includes(event.method)) {
				send({ type: "extension_ui_response", id: event.id, cancelled: true });
				return;
			}
			// The run is over: closing stdin lets the process exit.
			if (event.type === "agent_settled") {
				settled = true;
				aborted ||= event.aborted;
				proc.stdin.end();
				return;
			}
			// Transcript for the widget and the live view.
			const assistant = event.message?.role === "assistant";
			if (event.type === "message_start" && assistant) {
				run.streaming = "";
			} else if (event.type === "message_update" && event.assistantMessageEvent?.type === "text_delta") {
				run.streaming += event.assistantMessageEvent.delta;
			} else if (event.type === "tool_execution_start") {
				run.activity = callPreview(event.toolName, event.args);
				run.transcript.push({ kind: "call", tool: event.toolName, text: run.activity });
			} else if (event.type === "tool_execution_end") {
				const text = resultPreview(event.result);
				run.transcript.push({ kind: "result", tool: event.toolName, error: Boolean(event.isError), text });
			} else if (event.type === "message_end" && event.message?.role === "user") {
				const content = event.message.content;
				const text = clean(typeof content === "string" ? content : assistantText(event.message));
				const mine = run.pending.indexOf(text);
				if (mine >= 0) run.pending.splice(mine, 1);
				run.transcript.push({ kind: "prompt", text, user: mine >= 0 });
			} else if (event.type === "message_end" && assistant) {
				run.streaming = "";
				const text = clean(assistantText(event.message));
				if (text) run.transcript.push({ kind: "text", text });
				const error = event.message.errorMessage;
				if (error) run.transcript.push({ kind: "text", text: clean(error), error: true });
			} else {
				return;
			}
			// Renders are deferred, so this also covers the turn and cost updates below.
			store.host?.render();

			if (event.type !== "message_end" || !assistant) return;

			const message = event.message as AssistantMessage;
			last = message;
			run.turns++;
			run.cost += message.usage.cost.total;
			withHost((host) => host.appendUsage(message));
		};

		run.steer = (message) => proc.stdin.writable && (send({ type: "steer", message }), true);
		run.stop = () => {
			aborted = true;
			send({ type: "abort" });
			proc.stdin.end();
			kill("SIGTERM");
			// A second signal makes pi exit at once if the orderly shutdown hangs.
			setTimeout(() => kill("SIGTERM"), 5000).unref();
		};
		// A worker that dies early must not crash pi with EPIPE.
		proc.stdin.on("error", () => {});
		// The task goes in a JSON record: no argument size limit and no @file expansion.
		send({ type: "prompt", message: prompt });

		return new Promise<number | null>((resolve, reject) => {
			let buffer = "";
			proc.stdout.setEncoding("utf8");
			proc.stdout.on("data", (chunk: string) => {
				const lines = (buffer + chunk).split("\n");
				buffer = lines.pop() ?? "";
				lines.forEach(handleLine);
			});
			proc.stderr.on("data", (chunk) => {
				stderr += chunk;
			});
			proc.on("error", reject);
			proc.on("close", (exitCode) => {
				if (buffer.trim()) handleLine(buffer);
				resolve(exitCode);
			});
		}).then(
			(code) => {
				const output = last ? assistantText(last) : "";
				const failed =
					aborted || !settled || code !== 0 || last?.stopReason === "error" || last?.stopReason === "aborted";
				run.status = aborted ? "aborted" : failed ? "failed" : "done";
				if (!failed) return output || "(worker returned no output)";
				return [
					aborted ? "Worker was aborted." : code !== 0 ? `Worker exited with code ${code}.` : "Worker failed.",
					last?.errorMessage,
					stderr.trim().slice(-2000),
					output && `Last output:\n${output}`,
				]
					.filter(Boolean)
					.join("\n\n");
			},
			(error) => {
				run.status = "failed";
				return `Worker failed.\n\n${error instanceof Error ? error.message : String(error)}`;
			},
		).then((report) => {
			run.end = Date.now();
			run.steer = undefined;
			store.host?.update();
			return capReport(run, report);
		});
	}

	// Wakes the supervisor with the run's report when it arrives; byUser: resumed from the live view.
	// The header names what the user sent the worker directly during the run.
	function reportWhenDone(run: WorkerRun, finished: Promise<string>, details: StartDetails, task: string, byUser = false) {
		const from = run.transcript.length;
		finished.then((report) => {
			const first = (task.trim().split("\n")[0] ?? "").slice(0, 120);
			const status = details.action === "resumed" ? `${run.status} (resumed${byUser ? " by user" : ""})` : run.status;
			const typed = run.transcript.slice(from).filter((entry) => entry.kind === "prompt" && entry.user);
			const steers = typed.slice(byUser ? 1 : 0).map((entry) => JSON.stringify(firstLine(entry.text).slice(0, 120)));
			const note = steers.length ? `\nThe user also messaged the worker directly: ${steers.join(", ")}` : "";
			const header = `Worker #${run.id} (${run.worker}) ${status} — ${run.turns} turns, $${run.cost.toFixed(3)}, ${elapsed(run)}. Task: ${first}${note}`;
			const duration = run.end! - run.start;
			const reportDetails: ReportDetails = { ...details, byUser, status: run.status, turns: run.turns, cost: run.cost, duration, report };
			withHost((host) => host.wake(REPORT, `${header}\n\n${report}`, reportDetails));
		});
	}

	// A message typed in a worker's live view, handled like delegate with the worker's number:
	// steers it while it runs, resumes it once finished. Returns why it was refused.
	function userMessage(ctx: ExtensionContext, run: WorkerRun, text: string): string | undefined {
		if (isRunning(run)) {
			if (!run.steer?.(text)) return `Worker #${run.id} is finishing; send this again once it is done.`;
		} else if (runs.filter(isRunning).length >= MAX_RUNNING) {
			return `${MAX_RUNNING} workers are already running; wait for one to finish.`;
		} else {
			const details: StartDetails = { id: run.id, worker: run.worker, action: "resumed" };
			reportWhenDone(run, runWorker(ctx, run, text), details, text, true);
		}
		run.pending.push(clean(text));
	}

	pi.registerMessageRenderer(REPORT, (message, options, theme) => {
		const details = message.details as ReportDetails;
		const box = new Box(options.outputPad, 1, (text) => theme.bg("customMessageBg", text));
		const stats = [
			`worker #${details.id}`,
			details.worker,
			theme.fg(STATUS_COLOR[details.status], details.status),
			details.action === "resumed" && (details.byUser ? "resumed by user" : "resumed"),
			...usage(details),
			details.duration !== undefined && elapsed({ start: 0, end: details.duration }),
		];
		box.addChild(new Text(theme.fg("dim", stats.filter(Boolean).join(" · ")), 0, 0));
		box.addChild(
			options.expanded
				? new Markdown(details.report, 0, 0, getMarkdownTheme())
				: new Text(collapse(details.report, options, theme), 0, 0),
		);
		return box;
	});

	pi.registerTool({
		name: "delegate",
		label: "Delegate",
		description:
			"Start a worker agent in the background for complex coding, large research, reviews or long-running work that needs judgment: a separate pi process that can read, edit and write files and run commands. " +
			"With a worker number, send more instructions to that worker instead: steer it while it runs, or resume it once finished (it keeps its context). " +
			"Returns immediately; the worker's report arrives later as a message. " +
			"A new worker sees none of this conversation (unless fork is set), so the task must be self-contained.",
		promptSnippet:
			"Start a background worker agent for complex coding, large research, reviews or long-running work that needs judgment, or steer/resume one by its number; its report arrives later as a message",
		promptGuidelines: [
			"You are the supervisor in this session: you talk with the user, do most work yourself, hand complex work to workers with delegate and judge their results. Aim for the most thorough and correct result, not the fastest. Be thorough in checking, not in scope: add no work the user did not ask for.",
			"Do these yourself, without delegate: debugging services, investigating, running commands (including git), and small or medium edits (use edit/write, not bash). Use delegate only for complex work: multi-file changes, large research, independent parts that can run in parallel, or long-running work that needs judgment; when in doubt, do it yourself. Run plain processes to run or watch with monitor.",
			"Clarify ambiguous requests with the user before calling delegate.",
			"Scout briefly before you delegate (list files, grep, read the diff): enough to know the scope and the separate parts of the work; leave deeper understanding to workers. Start several workers at once (one delegate call each) for independent parts.",
			`Delegate workers that only read (research, review) can run in parallel with anything except a worker still editing what they read; never let two workers edit the same files. At most ${MAX_RUNNING} workers run at once: start the rest as reports arrive, and never drop a part or a review to fit.`,
			"The delegate worker sees none of this conversation: give delegate a self-contained task with the goal, relevant files and findings, constraints (say whether it may edit files), and how to verify the result; put in what you already know (exact files, functions, line ranges) so the worker doesn't rediscover it.",
			"Do not take a delegate worker's word that its work is correct: after a worker changes files (except trivial mechanical changes), start a fresh worker (never the author) to review the change and try to break it. Tell the reviewer what was asked and which files and functions the author's report names (other uncommitted changes in the tree are not its business), not what you think of the change; ask for findings with file and line, and tell it not to edit files in the repository (scratch files elsewhere are fine). For large or risky changes start two reviewers with different angles (e.g. correctness and edge cases; tests and fit with the request).",
			"When a review reports problems, send the findings you agree with and that are within the request, in full (file, line, why) and in one message, to the author (delegate with its worker number). When the author reports back, resume each reviewer whose findings you sent to check the fixes and that nothing else broke; never ask a reviewer to fix what it reviews. Stop when a review finds nothing that affects correctness or the request, or after three rounds; tell the user what is still open and which findings you rejected.",
			"For large research, audits and code-wide bug hunts where the findings are the result, start several delegate workers that each search in a different way (a narrow question needs only one), then have one fresh worker try to refute the findings, once, before you present them; call a finding nobody checked unverified.",
			"After delegate, do not wait, poll or start the same task again: keep talking with the user or end your turn. On each report while work is still going on, tell the user in a line or two what came back and what happens next; if a report says it was truncated, read the full file it names.",
			"For larger work go step by step (understand, design, implement, review) and read each step's reports before you plan the next. When the work is done, tell the user what changed, what was verified (by the author, a reviewer or you) and what was not, and anything you left out or cut short.",
			"Follow up on a delegate worker by its number: steer it while it runs, resume it once finished (it keeps its context, so describe only what is new); prefer resuming the worker that did the work over starting a new one for its fixes and next steps.",
			"Set fork on delegate only when the user explicitly asks the worker to get this conversation; otherwise workers start fresh.",
		],
		parameters: Type.Object({
			task: Type.String({
				description: "Self-contained task: goal, context, relevant files, constraints, and how to verify (when steering or resuming: only what is new)",
			}),
			worker: Type.Optional(
				Type.Number({ description: "Worker number to steer (if running) or resume (if finished)" }),
			),
			fork: Type.Optional(
				Type.Boolean({
					description:
						"Start the new worker with a copy of this conversation. Only when the user explicitly asks for it.",
				}),
			),
		}),
		// Not callable from other tools: a codemode script calling delegate would start
		// workers hidden from the transcript.
		exposure: "model-only",

		async execute(toolCallId, params, signal, _onUpdate, ctx) {
			// Resume (or steer) an existing worker, or start a new one.
			const found = runs.find((candidate) => candidate.id === params.worker);
			if (params.worker !== undefined && !found) {
				const known = runs.map((candidate) => `#${candidate.id}`).join(", ") || "none";
				throw new Error(`Unknown worker #${params.worker}; known workers: ${known}`);
			}
			if (found && isRunning(found)) {
				if (!found.steer?.(params.task)) {
					throw new Error(`Worker #${found.id} is finishing; resume it once its report arrives.`);
				}
				const text = `Message sent to worker #${found.id}; it gets it after its current tool calls. Its report will cover it.`;
				const details: StartDetails = { id: found.id, worker: found.worker, action: "steered" };
				return { content: [{ type: "text", text }], details };
			}
			const { model, thinking } = workerSettings(ctx);
			if (!found && !model) throw new Error("No model selected for the worker");
			if (runs.filter(isRunning).length >= MAX_RUNNING) {
				throw new Error(`${MAX_RUNNING} workers are already running; wait for their reports before delegating more.`);
			}
			const fork = !found && params.fork;
			if (fork && !ctx.sessionManager.getSessionFile()) throw new Error("fork needs a saved session");
			// Before newRun: a fork that fails must not leave a run behind.
			const session = fork ? forkSession(ctx, toolCallId) : undefined;
			const run = found ?? newRun(params.task, model as string, thinking);
			if (session) run.session = session;
			const action = found ? "resumed" : fork ? "forked" : "started";
			const finished = runWorker(ctx, run, params.task, fork ? FORK_PROMPT + params.task : params.task);
			const details: StartDetails = { id: run.id, worker: run.worker, action };

			if (!ctx.hasUI) {
				// Print/json mode exits after the prompt, which would kill a background worker: wait for it.
				const stop = () => run.stop?.();
				if (signal?.aborted) stop();
				else signal?.addEventListener("abort", stop, { once: true });
				const report = await finished;
				signal?.removeEventListener("abort", stop);
				return { content: [{ type: "text", text: report }], details, isError: run.status !== "done" };
			}

			reportWhenDone(run, finished, details, params.task);
			const text = `Worker #${run.id} ${action} (${run.worker}). Its report will arrive as a message when it finishes.`;
			return { content: [{ type: "text", text }], details };
		},

		renderCall(args, theme, context) {
			const task = context.expanded ? (args.task ?? "").trim() : firstLine(args.task ?? "");
			const target = args.worker !== undefined ? `#${args.worker} ` : args.fork ? "fork " : "";
			return new Text(`${theme.fg("toolTitle", theme.bold(`delegate ${target}`))}${theme.fg("muted", task)}`, 0, 0);
		},

		renderResult(result, _options, theme) {
			const details = result.details as StartDetails | undefined;
			if (!details?.action) return errorResult(result, theme);
			return new Text(theme.fg("dim", `worker #${details.id} ${details.action} · ${details.worker}`), 0, 0);
		},
	});

	pi.registerMessageRenderer(MONITOR_EVENT, (message, options, theme) => {
		const details = message.details as MonitorEventDetails;
		const box = new Box(options.outputPad, 0, (text) => theme.bg("customMessageBg", text));
		box.addChild(new Text(theme.fg("dim", details.header), 0, 0));
		if (details.text) box.addChild(new Text(collapse(details.text, options, theme), 0, 0));
		return box;
	});

	// Starts `command` in its own process group, logs stdout and stderr to a file, and
	// delivers stdout lines (batched) and the exit as monitor-event messages. With a cron
	// schedule, runs it at each matching minute instead, until stopped.
	function startMonitor(ctx: ExtensionContext, command: string, cron?: { expr: string; parsed: Cron }): MonitorRun {
		const id = ++store.monitorCount;
		// A cron monitor's later runs may come after a /reload, when ctx is stale.
		const cwd = ctx.cwd;
		const log = join(tmpdir(), `pi-monitor-${id}-${Date.now()}.log`);
		const fd = openSync(log, "a");
		const mon: MonitorRun = { id, command, pid: 0, log, status: "running", start: Date.now(), cron: cron?.expr };
		monitors.push(mon);
		prune(monitors);

		let pending: string[] = [];
		let more = 0;
		let timer: NodeJS.Timeout | undefined;
		let cronTimer: NodeJS.Timeout | undefined;
		let proc: ReturnType<typeof spawn> | undefined;
		let buffer = "";
		let stopped = false;
		let stoppedByUser = false;
		let finished = false;
		let events = 0;
		let lastEvent = Number.NEGATIVE_INFINITY;
		let muted = false;
		// Log size when the last event went out: the exit message only shows output after it.
		let delivered = 0;

		const send = (content: string, header: string, text: string) =>
			withHost((host) => host.wake(MONITOR_EVENT, content, { id, header, text } satisfies MonitorEventDetails));
		// Sends the pending batch, unless the supervisor is busy: then it waits for agent_settled.
		const deliver = () => {
			timer = undefined;
			if (store.host?.busy() || finished || !pending.length) return;
			const text = pending.join("\n") + (more ? `\n… +${more} more lines (see ${log})` : "");
			pending = [];
			more = 0;
			delivered = fstatSync(fd).size;
			lastEvent = Date.now();
			// The schedule already limits how often a cron monitor wakes us.
			if (cron || events++ < MONITOR_MAX_EVENTS) {
				send(`Monitor #${id}: ${text}`, `${monitorName(mon)} · ${elapsed(mon)}`, text);
				return;
			}
			muted = true;
			const notice = `Monitor #${id} muted after ${MONITOR_MAX_EVENTS} events; output is still logged at ${log}; you'll still get its exit.`;
			send(notice, `monitor #${id} · muted`, notice);
		};
		// Batches for a moment, then at most one event per MONITOR_WAKE_MS.
		const schedule = (delay: number) => {
			if (timer || finished || !pending.length) return;
			timer = setTimeout(deliver, Math.max(delay, lastEvent + MONITOR_WAKE_MS - Date.now()));
		};
		mon.wake = () => schedule(0);
		const onLine = (line: string) => {
			const text = clean(line).trimEnd().slice(0, MONITOR_LINE_CHARS);
			// Blank lines are not worth a turn.
			if (muted || !text.trim()) return;
			if (pending.length < MONITOR_BATCH_LINES) pending.push(text);
			else more++;
			schedule(MONITOR_BATCH_MS);
		};
		// One message for the exit, with the output not yet delivered (pending batch included).
		const finish = (code: number | null, signal: string | null) => {
			if (finished) return;
			finished = true;
			clearTimeout(timer);
			clearTimeout(cronTimer);
			closeSync(fd);
			Object.assign(mon, { end: Date.now(), code, status: stopped || code === null ? "stopped" : "exited" });
			store.host?.update();
			const what =
				mon.status === "exited"
					? `exited with code ${code}`
					: stopped
						? `was stopped${stoppedByUser ? " by the user" : ""}`
						: `stopped by ${signal}`;
			const lines = clean(readTail(log, 16 * 1024, delivered))
				.split("\n")
				.filter((line) => line.trim())
				.map((line) => line.trimEnd().slice(0, MONITOR_LINE_CHARS));
			const tail = lines.slice(-MONITOR_BATCH_LINES).join("\n");
			const earlier = lines.length > MONITOR_BATCH_LINES ? `… earlier lines in ${log}\n` : "";
			// A stopped cron monitor gets a short message: its quiet runs' output is in the log.
			const text = cron ? `log: ${log}` : tail ? `${earlier}${tail}` : `(no new output; log ${log})`;
			const summary = `${what} after ${elapsed(mon)}`;
			send(`Monitor #${id} ${summary}: ${firstLine(command)}\n\n${text}`, `${monitorName(mon)} · ${summary} · ${firstLine(command)}`, text);
		};

		// Spawns one run of the command; `done` gets its exit.
		const run = (done: (code: number | null, signal: string | null) => void) => {
			// detached: its own process group, so stopping it kills its children too.
			const child = spawn("bash", ["-c", command], {
				cwd,
				env: { ...process.env, ...UNATTENDED_ENV },
				detached: true,
				stdio: ["ignore", "pipe", fd],
			});
			proc = child;
			mon.pid = child.pid ?? 0;
			buffer = "";
			child.stdout?.setEncoding("utf8");
			child.stdout?.on("data", (chunk: string) => {
				if (finished) return;
				writeSync(fd, chunk);
				const lines = (buffer + chunk).split("\n");
				buffer = lines.pop() ?? "";
				lines.forEach(onLine);
			});
			// A failed spawn emits error, then close.
			child.on("error", (error) => !finished && writeSync(fd, `${error.message}\n`));
			child.on("close", (code, signal) => {
				proc = undefined;
				if (buffer && cron) onLine(buffer);
				done(code, signal);
			});
		};

		const killGroup = (signal: NodeJS.Signals) => {
			// pid 0 (spawn failed) would signal pi's own process group.
			if (!proc || mon.pid <= 0) return;
			try {
				process.kill(-mon.pid, signal);
			} catch {}
		};
		mon.stop = (byUser = false) => {
			stopped = true;
			stoppedByUser = byUser;
			const child = proc;
			killGroup("SIGTERM");
			setTimeout(() => proc && proc === child && killGroup("SIGKILL"), 3000).unref();
			if (cron) finish(null, null);
		};

		if (!cron) {
			run(finish);
		} else {
			const fire = () => {
				const now = Date.now();
				if (now >= (mon.next as number)) {
					const at = clock(now);
					writeSync(fd, `--- run ${new Date(now).toLocaleString()}${proc ? " skipped: previous run still going" : ""} ---\n`);
					if (!proc) run((code) => code && onLine(`run at ${at} exited with code ${code}`));
					mon.next = nextRun(cron.parsed, mon.next as number);
					store.host?.render();
				}
				// setTimeout waits at most ~24 days: wake at least daily until the next run is due.
				cronTimer = setTimeout(fire, Math.min((mon.next as number) - Date.now(), 86_400_000));
			};
			mon.next = nextRun(cron.parsed, Date.now());
			fire();
		}
		showWidget(ctx);
		return mon;
	}

	pi.registerTool({
		name: "monitor",
		label: "Monitor",
		description:
			"Run a bash command as a background process and get notified of its output. Returns immediately. " +
			"Every stdout line wakes you as a message: events are batched (≤10 lines, ≥10 s apart, held while you are busy), muted after 20; " +
			"stdout and stderr both go to a log file; one final message reports the exit code and the output not yet delivered. " +
			"With schedule (5-field cron, local time), the command runs at each matching minute until stopped: each run's stdout lines and failed runs wake you. " +
			"Stop a monitor with monitor({ stop: N }).",
		promptSnippet:
			"Run a bash command in the background (dev server, long build or test run, log tail, polling) or on a cron schedule; stdout lines arrive as messages, plus one on exit",
		promptGuidelines: [
			"Use monitor instead of delegate when the job is just a process to run or watch: a dev server, a long build or test run, tailing a log, or polling until something is ready (e.g. `until curl -sf localhost:3000 >/dev/null; do sleep 2; done; echo ready`); for such jobs use delegate only when watching them needs an agent's judgment.",
			"Each stdout line of a monitor command wakes you: print only lines worth reacting to — filter with grep --line-buffered and redirect noisy output to a file; you can read the monitor's log file any time.",
			"For recurring checks use monitor with a cron schedule, and make its command print only when something needs attention (quiet runs don't wake you); monitor schedules only run while this pi session is open.",
		],
		parameters: Type.Object({
			command: Type.Optional(Type.String({ description: "Bash command to run in the background" })),
			schedule: Type.Optional(
				Type.String({ description: "Cron expression (minute hour day-of-month month day-of-week, local time) to run command on" }),
			),
			stop: Type.Optional(Type.Number({ description: "Monitor number to stop (instead of command)" })),
		}),
		// Not callable from other tools: a codemode script must not start hidden processes.
		exposure: "model-only",

		async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
			// Print/json mode exits after the prompt and would never deliver the events.
			if (!ctx.hasUI) throw new Error("monitor needs an interactive session; use bash instead");
			if ((params.command === undefined) === (params.stop === undefined)) {
				throw new Error("Give monitor exactly one of command or stop");
			}
			if (params.stop !== undefined) {
				const mon = monitors.find((candidate) => candidate.id === params.stop);
				if (!mon || !isRunning(mon)) throw new Error(`Monitor #${params.stop} is not running`);
				mon.stop?.();
				const summary = `Monitor #${mon.id} stopped.`;
				return { content: [{ type: "text", text: summary }], details: { id: mon.id, summary } };
			}
			const parsed = params.schedule === undefined ? undefined : parseCron(params.schedule);
			// Fails for expressions that never match (e.g. Feb 30) before anything starts.
			if (parsed) nextRun(parsed, Date.now());
			const mon = startMonitor(ctx, params.command as string, parsed && { expr: params.schedule!.trim(), parsed });
			const summary = mon.cron
				? `Cron monitor #${mon.id} scheduled (${mon.cron}), next run ${clock(mon.next as number)}.`
				: `Monitor #${mon.id} started (pid ${mon.pid}).`;
			const text = `${summary} Each${mon.cron ? " run's" : ""} stdout line is delivered to you as an event; full output (stdout+stderr) in ${mon.log}. Stop it with monitor({ stop: ${mon.id} }).`;
			return { content: [{ type: "text", text }], details: { id: mon.id, summary } satisfies MonitorStartDetails };
		},

		renderCall(args, theme) {
			const what =
				args.stop !== undefined ? `stop #${args.stop}` : `${args.schedule ? `[${args.schedule}] ` : ""}${firstLine(args.command ?? "")}`;
			return new Text(`${theme.fg("toolTitle", theme.bold("monitor "))}${theme.fg("muted", what)}`, 0, 0);
		},

		renderResult(result, _options, theme) {
			const details = result.details as MonitorStartDetails | undefined;
			if (!details?.summary) return errorResult(result, theme);
			return new Text(theme.fg("dim", details.summary), 0, 0);
		},
	});
}
