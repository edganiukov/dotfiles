/**
 * Supervisor Extension
 *
 * Every session runs as a supervisor: it talks to the user and uses its own
 * tools (read, search, bash, codemode, MCP and other tools) for lookups and
 * quick actions, and hands coding and long-running work (monitoring, waiting
 * on a process) to a worker through `delegate`.
 * The worker is a separate `pi --mode rpc` process with the normal tools and
 * none of this conversation, so the supervisor has to put all it needs in the
 * task. With `fork` it starts from a copy of this conversation instead.
 *
 * `delegate` with a worker number steers that worker while it runs (an RPC
 * steer message; its final report covers it) or resumes it once finished.
 * Each worker keeps a session file in a temp dir of this pi process; its
 * process exits after every run (stdin EOF), and a resume respawns it with
 * `--session <file>`, so idle workers cost nothing and keep their context.
 *
 * /supervisor-settings picks the supervisor and worker models and thinking
 * levels, saved to ~/.pi/agent/supervisor.json. Supervisor choices apply to
 * the current session right away and to new sessions started without
 * --model/--models/--thinking; unset worker fields mean "same as supervisor".
 *
 * Workers run in the background: delegate returns right away, so the
 * supervisor keeps talking with the user, and up to MAX_RUNNING workers run at
 * once. Each report comes back as a "worker-report" message; only the last
 * running worker's report starts a supervisor turn, so a batch costs one turn.
 * Without a UI (print/json mode) pi would exit and kill them, so delegate
 * waits for the worker and returns its report instead (no steering there).
 *
 * Running workers are listed below the editor (no footer status). alt+w opens
 * a list of this session's workers: Enter opens the selected worker's live
 * transcript (Esc goes back to the list), x stops a worker, Esc closes.
 */

import { spawn } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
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
	fuzzyFilter,
	Input,
	Markdown,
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
// The supervisor reads and runs quick commands; file edits go through a worker.
const WORKER_ONLY_TOOLS = ["edit", "write"];
const SUPERVISOR_TOOLS = ["read", "bash", "grep", "find", "ls", "delegate"];
const THINKING_LEVELS = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];
// Explicit CLI choices win over the saved supervisor defaults.
const MODEL_FLAGS = ["--model", "--models", "--thinking"];
const SAME = "same as supervisor";
const VIEW_SHORTCUT = "alt+w";
const WIDGET = "supervisor-workers";
const MAX_RUNS = 20;
const MAX_RUNNING = 4;
const REPORT = "worker-report";
// Reports stay in the supervisor's context for the rest of the session.
const REPORT_LIMITS = { maxBytes: 16 * 1024, maxLines: 400 };
// Extension dialogs in a worker would wait forever for an answer: we cancel them.
const DIALOGS = ["select", "confirm", "input", "editor"];

const WORKER_PROMPT = `You are a worker agent. A supervisor delegated this task to you; you cannot ask the user or the supervisor questions. Other workers may be working in the same repository at the same time: only touch what your task is about.
Do the task completely, then reply with a short report. First line: done, partial or blocked. Then: what changed (files and behaviour); the checks you ran with their results, and the ones you did not run; anything left unresolved. Verification means a command you actually ran. No file dumps or long logs.
For monitoring or waiting tasks, keep checking with sensible pauses until the condition is met, it clearly fails, or the task's time limit passes, then report.
If the task is unclear or blocked, do not guess at risky changes: stop and explain what you need.
If the conversation contains the supervisor's earlier discussion, treat it as background: your assignment is the latest message.`;

type ThinkingLevel = ReturnType<ExtensionAPI["getThinkingLevel"]>;

interface ModelSettings {
	model?: string;
	thinking?: string;
}

interface Config {
	supervisor?: ModelSettings;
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
	status: RunStatus;
	turns: number;
	cost: number;
	report: string;
}

// One transcript item: a supervisor message (task, steer or resume), assistant text
// (error = failed turn), a tool call or a tool result.
interface Entry {
	kind: "prompt" | "text" | "call" | "result";
	text: string;
	tool?: string;
	error?: boolean;
}

// In-memory record of one worker, for the widget, the live view, steering and resuming.
// task is the latest prompt; turns and cost add up over all its runs; start/end are the latest run's.
interface WorkerRun {
	id: number;
	task: string;
	worker: string;
	// --model/--thinking, reused on resume.
	args: string[];
	session: string;
	turns: number;
	cost: number;
	status: RunStatus;
	start: number;
	end?: number;
	transcript: Entry[];
	streaming: string;
	activity?: string;
	stop?: () => void;
	// False when the worker can no longer take messages (it is finishing).
	steer?: (message: string) => boolean;
}

const STATUS_COLOR = { running: "accent", done: "success", failed: "error", aborted: "warning" } as const;

const configPath = () => join(getAgentDir(), "supervisor.json");

function loadConfig(): Config {
	try {
		return JSON.parse(readFileSync(configPath(), "utf8"));
	} catch {
		return {};
	}
}

function saveSetting(section: keyof Config, key: keyof ModelSettings, value: string | undefined) {
	const config = loadConfig();
	// JSON.stringify drops undefined, so clearing a field removes it from the file.
	config[section] = { ...config[section], [key]: value };
	writeFileSync(configPath(), `${JSON.stringify(config, null, 2)}\n`);
}

const modelName = (model: { provider: string; id: string }) => `${model.provider}/${model.id}`;

function findModel(ctx: ExtensionContext, name: string) {
	const slash = name.indexOf("/");
	return ctx.modelRegistry.find(name.slice(0, slash), name.slice(slash + 1));
}

// Compiled pi is its own executable; under node or bun, rerun the CLI script.
function piCommand(args: string[]): [string, string[]] {
	const runtime = /^(node|bun)(\.exe)?$/.test(basename(process.execPath));
	return runtime ? [process.execPath, [process.argv[1], ...args]] : [process.execPath, args];
}

function assistantText(message: AssistantMessage): string {
	return message.content
		.flatMap((part) => (part.type === "text" ? [part.text] : []))
		.join("\n")
		.trim();
}

// Worker output ends up in our own UI: drop escape sequences and control characters.
function clean(text: string): string {
	return stripTerminalSequences(text)
		.replace(/\t/g, "    ")
		.replace(/[\x00-\x08\x0b-\x1f\x7f]/g, "");
}

function callPreview(name: string, args: any): string {
	const main = args?.command ?? args?.path ?? args?.pattern;
	const shown = typeof main === "string" ? main : JSON.stringify(args ?? {});
	return clean(`${name} ${shown}`).replace(/\s+/g, " ").slice(0, 200);
}

function resultPreview(result: any): string {
	const text = clean(
		(result?.content ?? []).flatMap((part: any) => (part.type === "text" ? [part.text] : [])).join("\n"),
	).trim();
	const kept = text.split("\n").slice(0, 12).join("\n").slice(0, 1500);
	return kept.length < text.length ? `${kept}\n…` : kept;
}

function elapsed(run: WorkerRun): string {
	const seconds = Math.round(((run.end ?? Date.now()) - run.start) / 1000);
	return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m${String(seconds % 60).padStart(2, "0")}s`;
}

// SettingsList submenu: a list with type-to-filter, since there are ~50 models.
function picker(
	theme: Theme,
	keybindings: KeybindingsManager,
	title: string,
	options: string[],
	current: string,
	done: (value?: string) => void,
): Component {
	const listKeys = [
		"tui.select.up",
		"tui.select.down",
		"tui.select.pageUp",
		"tui.select.pageDown",
		"tui.select.confirm",
		"tui.select.cancel",
	];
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

export default function (pi: ExtensionAPI) {
	if (process.env[WORKER_ENV]) return;

	const runs: WorkerRun[] = [];
	let runCount = 0;
	// Reports sent after shutdown would land in a torn-down (or the next) session.
	let shutdown = false;
	// Captured by the widget factory (set when a run starts) to repaint on worker progress.
	let liveTui: TUI | undefined;
	let sessionDir: string | undefined;

	// Worker sessions only need to live as long as this pi process.
	function workerSessionDir() {
		if (!sessionDir) {
			const dir = mkdtempSync(join(tmpdir(), "pi-supervisor-"));
			process.once("exit", () => rmSync(dir, { recursive: true, force: true }));
			sessionDir = dir;
		}
		return sessionDir;
	}

	function workerSettings(ctx: ExtensionContext) {
		const { worker = {} } = loadConfig();
		const model = worker.model ?? (ctx.model ? modelName(ctx.model) : undefined);
		return { model, thinking: worker.thinking ?? pi.getThinkingLevel() };
	}

	async function applySupervisorDefaults(ctx: ExtensionContext) {
		const { supervisor = {} } = loadConfig();
		if (supervisor.model && supervisor.model !== (ctx.model && modelName(ctx.model))) {
			const model = findModel(ctx, supervisor.model);
			if (!model) ctx.ui.notify(`Supervisor model ${supervisor.model} not found`, "warning");
			else if (!(await pi.setModel(model))) ctx.ui.notify(`No API key for ${supervisor.model}`, "warning");
		}
		if (supervisor.thinking) pi.setThinkingLevel(supervisor.thinking as ThinkingLevel);
	}

	function showWidget(ctx: ExtensionContext) {
		if (ctx.mode !== "tui") return;
		if (!runs.some((run) => run.status === "running")) {
			ctx.ui.setWidget(WIDGET, undefined);
			return;
		}
		ctx.ui.setWidget(
			WIDGET,
			(tui, theme) => {
				liveTui = tui;
				return {
					render: (width: number) => [
						...runs
							.filter((run) => run.status === "running")
							.map((run) => {
								const parts = [
									`worker #${run.id}`,
									run.worker,
									`${run.turns} turns`,
									`$${run.cost.toFixed(3)}`,
									run.activity && `→ ${run.activity}`,
								];
								const line = parts.filter(Boolean).join(" · ");
								return truncateToWidth(` ${theme.fg("accent", "●")} ${theme.fg("muted", line)}`, width);
							}),
						truncateToWidth(theme.fg("dim", `   ${VIEW_SHORTCUT} workers`), width),
					],
					invalidate() {},
				};
			},
			{ placement: "belowEditor" },
		);
	}

	// Full-screen live transcript of one worker run; leaving it leaves the worker alone, x stops it.
	function workerView(
		tui: TUI,
		theme: Theme,
		keybindings: KeybindingsManager,
		back: () => void,
		run: WorkerRun,
	): Component {
		let top = 0;
		let follow = true;
		let page = 1;
		let maxTop = 0;
		let cache = new WeakMap<Entry, { width: number; lines: string[] }>();

		const entryLines = (entry: Entry, width: number): string[] => {
			const cached = cache.get(entry);
			if (cached?.width === width) return cached.lines;
			const wrap = (text: string, columns: number) => (text ? wrapTextWithAnsi(text, Math.max(1, columns)) : []);
			let lines: string[];
			if (entry.kind === "prompt") {
				lines = [theme.fg("muted", "Supervisor"), ...wrap(entry.text, width), ""];
			} else if (entry.kind === "call") {
				lines = wrap(`→ ${entry.text}`, width).map((line) => theme.fg("accent", line));
			} else if (entry.kind === "result") {
				lines = [
					theme.fg(entry.error ? "error" : "muted", `  ${entry.error ? "✗" : "✓"} ${entry.tool}`),
					...wrap(entry.text, width - 4).map((line) => theme.fg("dim", `    ${line}`)),
					"",
				];
			} else {
				lines = [...wrap(entry.text, width).map((line) => (entry.error ? theme.fg("error", line) : line)), ""];
			}
			cache.set(entry, { width, lines });
			return lines;
		};

		const scroll = (delta: number) => {
			top = Math.max(0, Math.min(maxTop, (follow ? maxTop : top) + delta));
			follow = top >= maxTop;
		};

		return {
			// PageUp/PageDown scroll this view instead of the fullscreen transcript.
			capturesViewportInput: true,
			render(width: number): string[] {
				const height = Math.max(5, tui.terminal.rows);
				const inner = Math.max(1, width - 2);
				const header = [
					theme.fg("accent", theme.bold(`worker #${run.id}`)),
					run.worker,
					theme.fg(STATUS_COLOR[run.status], run.status),
					`${run.turns} turns`,
					`$${run.cost.toFixed(3)}`,
					elapsed(run),
				].join(theme.fg("dim", " · "));
				const body = [
					...run.transcript.flatMap((entry) => entryLines(entry, inner)),
					...(run.streaming ? wrapTextWithAnsi(clean(run.streaming), inner) : []),
				];
				page = height - 4;
				maxTop = Math.max(0, body.length - page);
				top = follow ? maxTop : Math.min(top, maxTop);
				const visible = body.slice(top, top + page);
				while (visible.length < page) visible.push("");
				const hint = `↑↓ scroll · pgup/pgdn page · x stop worker · esc back · ${follow ? "following" : "scrolled"}`;
				const rule = theme.fg("border", "─".repeat(inner));
				// Pad every line so the overlay fully covers the chat underneath.
				return [header, rule, ...visible, rule, theme.fg("dim", hint)].map((line) =>
					truncateToWidth(` ${line}`, width, "…", true),
				);
			},
			handleInput(data: string) {
				if (keybindings.matches(data, "tui.select.cancel")) return back();
				if (data === "x") run.stop?.();
				else if (keybindings.matches(data, "tui.select.up")) scroll(-1);
				else if (keybindings.matches(data, "tui.select.down")) scroll(1);
				else if (keybindings.matches(data, "tui.select.pageUp")) scroll(-page);
				else if (keybindings.matches(data, "tui.select.pageDown")) scroll(page);
				else return;
				tui.requestRender();
			},
			invalidate() {
				cache = new WeakMap();
			},
		};
	}

	// Full-screen list of this session's workers, newest first; Enter opens the selected one's live view.
	function workerList(
		tui: TUI,
		theme: Theme,
		keybindings: KeybindingsManager,
		done: () => void,
	): Component & { dispose(): void } {
		let selected = runs.findLast((run) => run.status === "running") ?? runs.at(-1);
		let view: Component | undefined;
		let top = 0;
		// Keep elapsed times moving while workers are quiet (e.g. a long command).
		const timer = setInterval(() => runs.some((run) => run.status === "running") && tui.requestRender(), 1000);
		const shown = () => [...runs].reverse();

		const move = (delta: number) => {
			const list = shown();
			const index = selected ? list.indexOf(selected) : -1;
			selected = list[Math.max(0, Math.min(list.length - 1, index + delta))] ?? selected;
		};

		const row = (run: WorkerRun, width: number) => {
			const current = run === selected;
			const task = clean(run.task).trim().split("\n")[0];
			const stats = [run.worker, `${run.turns} turns`, `$${run.cost.toFixed(3)}`, elapsed(run), task].join(" · ");
			const line = [
				current ? theme.fg("accent", "→") : " ",
				theme.fg(STATUS_COLOR[run.status], run.status.padEnd(7)),
				current ? theme.fg("accent", theme.bold(`#${run.id}`)) : `#${run.id}`,
				current ? stats : theme.fg("muted", stats),
			].join(" ");
			return truncateToWidth(line, width);
		};

		return {
			capturesViewportInput: true,
			render(width: number): string[] {
				if (view) return view.render(width);
				const height = Math.max(5, tui.terminal.rows);
				const inner = Math.max(1, width - 2);
				const list = shown();
				// Old runs get pruned (MAX_RUNS); fall back to the newest.
				if (!selected || !list.includes(selected)) selected = list[0];
				const page = height - 4;
				const index = selected ? list.indexOf(selected) : 0;
				top = Math.max(0, index - page + 1, Math.min(top, index));
				const visible = list.slice(top, top + page).map((run) => row(run, inner));
				while (visible.length < page) visible.push("");
				const title = theme.fg("accent", theme.bold("Workers"));
				const hint = "↑↓ select · enter view · x stop worker · esc close";
				const rule = theme.fg("border", "─".repeat(inner));
				// Pad every line so the overlay fully covers the chat underneath.
				return [title, rule, ...visible, rule, theme.fg("dim", hint)].map((line) =>
					truncateToWidth(` ${line}`, width, "…", true),
				);
			},
			handleInput(data: string) {
				if (view) return view.handleInput?.(data);
				if (keybindings.matches(data, "tui.select.cancel")) return done();
				if (keybindings.matches(data, "tui.select.up")) move(-1);
				else if (keybindings.matches(data, "tui.select.down")) move(1);
				else if (keybindings.matches(data, "tui.select.confirm") && selected) {
					const back = () => {
						view = undefined;
						tui.requestRender();
					};
					view = workerView(tui, theme, keybindings, back, selected);
				} else if (data === "x" && selected?.status === "running") selected.stop?.();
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

	async function openView(ctx: ExtensionContext) {
		if (!runs.length) {
			ctx.ui.notify("No workers have run in this session yet", "info");
			return;
		}
		await ctx.ui.custom<void>(
			(tui, theme, keybindings, done) => workerList(tui, theme, keybindings, done),
			{ overlay: true, overlayOptions: { width: "100%", maxHeight: "100%", row: 0, col: 0 } },
		);
	}

	pi.on("session_start", async (event, ctx) => {
		const kept = pi.getActiveTools().filter((name) => !WORKER_ONLY_TOOLS.includes(name));
		pi.setActiveTools([...new Set([...kept, ...SUPERVISOR_TOOLS])]);
		const explicit = process.argv.some((arg) => MODEL_FLAGS.includes(arg.split("=")[0]));
		if ((event.reason === "startup" || event.reason === "new") && !explicit) await applySupervisorDefaults(ctx);
	});

	pi.on("session_shutdown", () => {
		shutdown = true;
		for (const run of runs) if (run.status === "running") run.stop?.();
	});

	pi.registerShortcut(VIEW_SHORTCUT, {
		description: "List delegate workers and their live transcripts",
		handler: (ctx) => openView(ctx),
	});

	pi.registerCommand("supervisor-settings", {
		description: "Choose the supervisor and worker models and thinking levels",
		handler: async (_args, ctx) => {
			if (ctx.mode !== "tui") {
				ctx.ui.notify("/supervisor-settings requires the TUI", "error");
				return;
			}
			const models = (
				ctx.scopedModels.length ? ctx.scopedModels.map((scoped) => scoped.model) : ctx.modelRegistry.getAvailable()
			).map(modelName);
			const { worker = {} } = loadConfig();
			// ctx.model is a snapshot: remember what we actually switched to.
			let supervisorModel = ctx.model ? modelName(ctx.model) : "none";

			await ctx.ui.custom<void>((tui, theme, keybindings, done) => {
				const submenu = (title: string, options: string[]) => (current: string, close: (value?: string) => void) =>
					picker(theme, keybindings, title, options, current, close);
				const items: SettingItem[] = [
					{
						id: "supervisor-model",
						label: "Supervisor model",
						description: "Used now and saved as the default for new sessions",
						currentValue: supervisorModel,
						submenu: submenu("Supervisor model", models),
					},
					{
						id: "supervisor-thinking",
						label: "Supervisor thinking",
						description: "Used now and saved as the default for new sessions",
						currentValue: pi.getThinkingLevel(),
						submenu: submenu("Supervisor thinking", THINKING_LEVELS),
					},
					{
						id: "worker-model",
						label: "Worker model",
						description: "Model of the pi process started by delegate",
						currentValue: worker.model ?? SAME,
						submenu: submenu("Worker model", [SAME, ...models]),
					},
					{
						id: "worker-thinking",
						label: "Worker thinking",
						description: "Thinking level of the pi process started by delegate",
						currentValue: worker.thinking ?? SAME,
						submenu: submenu("Worker thinking", [SAME, ...THINKING_LEVELS]),
					},
				];

				const change = async (id: string, value: string) => {
					if (id === "supervisor-model") {
						const model = findModel(ctx, value);
						if (model && (await pi.setModel(model))) {
							supervisorModel = value;
							saveSetting("supervisor", "model", value);
							// setModel falls back to pi's default thinking; keep ours, as a new session would.
							const { thinking } = loadConfig().supervisor ?? {};
							if (thinking) pi.setThinkingLevel(thinking as ThinkingLevel);
						} else {
							ctx.ui.notify(model ? `No API key for ${value}` : `Model ${value} not found`, "error");
						}
						list.updateValue(id, supervisorModel);
						list.updateValue("supervisor-thinking", pi.getThinkingLevel());
					} else if (id === "supervisor-thinking") {
						pi.setThinkingLevel(value as ThinkingLevel);
						list.updateValue(id, pi.getThinkingLevel());
						saveSetting("supervisor", "thinking", pi.getThinkingLevel());
					} else {
						saveSetting("worker", id === "worker-model" ? "model" : "thinking", value === SAME ? undefined : value);
					}
					tui.requestRender();
				};

				const list = new SettingsList(
					items,
					items.length,
					getSettingsListTheme(),
					(id, value) => {
						change(id, value).catch((error) => ctx.ui.notify(String(error), "error"));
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
		const id = ++runCount;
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
		};
		runs.push(run);
		// Drop the oldest finished run: running ones must stay visible and stoppable.
		const old = runs.findIndex((candidate) => candidate.status !== "running");
		if (runs.length > MAX_RUNS && old >= 0) runs.splice(old, 1);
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

	// Runs `task` in a worker process on the run's session; resolves with the capped
	// report once the run settles and the process exits.
	function runWorker(ctx: ExtensionContext, run: WorkerRun, task: string): Promise<string> {
		let last: AssistantMessage | undefined;
		let stderr = "";
		let aborted = false;
		let settled = false;

		Object.assign(run, { task, status: "running", start: Date.now(), end: undefined, activity: undefined });
		showWidget(ctx);

		const env: NodeJS.ProcessEnv = { ...process.env, [WORKER_ENV]: "1" };
		// tmux.ts would otherwise publish the worker's state to the supervisor's pane.
		delete env.TMUX;
		delete env.TMUX_PANE;

		const [command, args] = piCommand([
			"--mode", "rpc",
			...run.args,
			"--append-system-prompt", WORKER_PROMPT,
			"--session", run.session,
		]);
		const proc = spawn(command, args, { cwd: ctx.cwd, env, stdio: ["pipe", "pipe", "pipe"] });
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
				run.transcript.push({ kind: "call", text: run.activity });
			} else if (event.type === "tool_execution_end") {
				const text = resultPreview(event.result);
				run.transcript.push({ kind: "result", tool: event.toolName, error: Boolean(event.isError), text });
			} else if (event.type === "message_end" && event.message?.role === "user") {
				const content = event.message.content;
				run.transcript.push({ kind: "prompt", text: clean(typeof content === "string" ? content : assistantText(event.message)) });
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
			liveTui?.requestRender();

			if (event.type !== "message_end" || !assistant) return;

			const message = event.message as AssistantMessage;
			last = message;
			run.turns++;
			run.cost += message.usage.cost.total;
			pi.appendUsage({
				kind: "subagent",
				provider: message.provider,
				model: message.model,
				usage: message.usage,
				note: "worker",
			});
		};

		run.steer = (message) => proc.stdin.writable && (send({ type: "steer", message }), true);
		run.stop = () => {
			aborted = true;
			send({ type: "abort" });
			proc.stdin.end();
			proc.kill("SIGTERM");
			// A second signal makes pi exit at once if the orderly shutdown hangs.
			setTimeout(() => proc.kill("SIGTERM"), 5000).unref();
		};
		// A worker that dies early must not crash pi with EPIPE.
		proc.stdin.on("error", () => {});
		// The task goes in a JSON record: no argument size limit and no @file expansion.
		send({ type: "prompt", message: task });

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
				return failed
					? [
							aborted ? "Worker was aborted." : code !== 0 ? `Worker exited with code ${code}.` : "Worker failed.",
							last?.errorMessage,
							stderr.trim().slice(-2000),
							output && `Last output:\n${output}`,
						]
							.filter(Boolean)
							.join("\n\n")
					: output || "(worker returned no output)";
			},
			(error) => {
				run.status = "failed";
				return `Worker failed.\n\n${error instanceof Error ? error.message : String(error)}`;
			},
		).then((report) => {
			run.end = Date.now();
			run.steer = undefined;
			showWidget(ctx);
			liveTui?.requestRender();
			return capReport(run, report);
		});
	}

	pi.registerMessageRenderer(REPORT, (message, options, theme) => {
		const details = message.details as ReportDetails;
		const box = new Box(options.outputPad, 1, (text) => theme.bg("customMessageBg", text));
		const stats = [
			`worker #${details.id}`,
			details.worker,
			theme.fg(STATUS_COLOR[details.status], details.status),
			details.action === "resumed" && "resumed",
			`${details.turns} turns`,
			`$${details.cost.toFixed(3)}`,
		]
			.filter(Boolean)
			.join(" · ");
		box.addChild(new Text(theme.fg("dim", stats), 0, 0));
		if (options.expanded) {
			box.addChild(new Markdown(details.report, 0, 0, getMarkdownTheme()));
		} else {
			const lines = details.report.split("\n");
			let preview = lines.slice(0, 8).join("\n");
			if (lines.length > 8) {
				preview += `\n${theme.fg("dim", `… ${lines.length - 8} more lines`)} (${options.keyHint("app.tools.expand", "to expand")})`;
			}
			box.addChild(new Text(preview, 0, 0));
		}
		return box;
	});

	pi.registerTool({
		name: "delegate",
		label: "Delegate",
		description:
			"Start a worker agent in the background for coding or long-running work (monitoring, waiting on a process): a separate pi process that can read, edit and write files and run commands. " +
			"With a worker number, send more instructions to that worker instead: steer it while it runs, or resume it once finished (it keeps its context). " +
			"Returns immediately; the worker's report arrives later as a message. " +
			"A new worker sees none of this conversation (unless fork is set), so the task must be self-contained.",
		promptSnippet:
			"Start a background worker agent for coding or long-running work (monitoring, waiting on a process), or steer/resume one by its number; its report arrives later as a message",
		promptGuidelines: [
			"You are the supervisor in this session: you talk with the user and use your own tools directly (read, search, bash for quick commands, codemode, MCP and other tools) for lookups and quick actions; use delegate for coding (editing files, multi-step changes, builds and test runs, debugging) and for long-running work such as monitoring something or waiting on a process.",
			"Run quick one-off commands yourself with bash instead of delegate (e.g. git status, diff, log, commit); never edit files with bash, use delegate for that.",
			"Clarify ambiguous requests with the user before calling delegate.",
			"The delegate worker sees none of this conversation: give delegate a self-contained task with the goal, relevant files and findings, constraints, and how to verify the result.",
			"For reviews or verification with delegate, describe what to check, not your conclusion.",
			"delegate starts the worker in the background and returns immediately; its report arrives later as a message. After delegate, do not wait, poll or re-delegate: keep talking with the user or end your turn.",
			"Start several workers (one delegate call each) only for independent parts that touch different files; never let two delegate workers edit the same files.",
			"When a delegate report arrives, check it (re-read changed files when it matters) and summarize for the user; call delegate again for fixes or follow-ups.",
			"To give a running delegate worker more instructions, call delegate with its worker number; to follow up on a finished worker's work (fixes, next steps), resume it with delegate and its worker number instead of starting a new one — it keeps its context, so describe only what is new.",
			"Set fork on delegate only when the user explicitly asks the worker to get this conversation; otherwise workers start fresh.",
		],
		parameters: Type.Object({
			task: Type.String({
				description: "Self-contained task: goal, context, relevant files, constraints, and how to verify",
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
			const full = () => {
				if (runs.filter((run) => run.status === "running").length < MAX_RUNNING) return;
				throw new Error(`${MAX_RUNNING} workers are already running; wait for their reports before delegating more.`);
			};
			let run: WorkerRun;
			let finished: Promise<string>;
			let action: StartDetails["action"];

			if (params.worker !== undefined) {
				const found = runs.find((candidate) => candidate.id === params.worker);
				if (!found) {
					const known = runs.map((candidate) => `#${candidate.id}`).join(", ") || "none";
					throw new Error(`Unknown worker #${params.worker}; known workers: ${known}`);
				}
				run = found;
				if (run.status === "running") {
					if (!run.steer?.(params.task)) {
						throw new Error(`Worker #${run.id} is finishing; resume it once its report arrives.`);
					}
					return {
						content: [
							{
								type: "text",
								text: `Message sent to worker #${run.id}; it gets it after its current tool calls. Its report will cover it.`,
							},
						],
						details: { id: run.id, worker: run.worker, action: "steered" } satisfies StartDetails,
					};
				}
				full();
				action = "resumed";
				finished = runWorker(ctx, run, params.task);
			} else {
				const { model, thinking } = workerSettings(ctx);
				if (!model) throw new Error("No model selected for the worker");
				full();
				if (params.fork && !ctx.sessionManager.getSessionFile()) throw new Error("fork needs a saved session");
				run = newRun(params.task, model, thinking);
				if (params.fork) run.session = forkSession(ctx, toolCallId);
				action = params.fork ? "forked" : "started";
				finished = runWorker(ctx, run, params.task);
			}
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

			finished.then((report) => {
				if (shutdown) return;
				const task = (params.task.trim().split("\n")[0] ?? "").slice(0, 120);
				const status = action === "resumed" ? `${run.status} (resumed)` : run.status;
				const header = `Worker #${run.id} (${run.worker}) ${status} — ${run.turns} turns, $${run.cost.toFixed(3)}. Task: ${task}`;
				const reportDetails: ReportDetails = { ...details, status: run.status, turns: run.turns, cost: run.cost, report };
				pi.sendMessage(
					{ customType: REPORT, content: `${header}\n\n${report}`, display: true, details: reportDetails },
					// Only the last running worker starts a turn: earlier reports are in the context by then.
					{ deliverAs: "followUp", triggerTurn: !runs.some((other) => other.status === "running") },
				);
			});
			return {
				content: [
					{
						type: "text",
						text: `Worker #${run.id} ${action} (${run.worker}). Its report will arrive as a message when it finishes.`,
					},
				],
				details,
			};
		},

		renderCall(args, theme, context) {
			const task = (args.task ?? "").trim();
			const shown = context.expanded ? task : (task.split("\n")[0] ?? "");
			const target = args.worker !== undefined ? `#${args.worker} ` : args.fork ? "fork " : "";
			return new Text(`${theme.fg("toolTitle", theme.bold(`delegate ${target}`))}${theme.fg("muted", shown)}`, 0, 0);
		},

		renderResult(result, _options, theme) {
			const details = result.details as StartDetails | undefined;
			if (!details) {
				const text = result.content[0]?.type === "text" ? result.content[0].text : "";
				return new Text(theme.fg("error", text), 0, 0);
			}
			return new Text(theme.fg("dim", `worker #${details.id} ${details.action} · ${details.worker}`), 0, 0);
		},
	});
}
