/**
 * Supervisor Extension
 *
 * Every session runs as a supervisor: it talks to the user, reads code to
 * gather context, and hands every change to a worker through `delegate`.
 * The worker is a separate `pi` process with the normal tools and none of
 * this conversation, so the supervisor has to put all it needs in the task.
 *
 * /supervisor-settings picks the supervisor and worker models and thinking
 * levels, saved to ~/.pi/agent/supervisor.json. Supervisor choices apply to
 * the current session right away and to new sessions started without
 * --model/--models/--thinking; unset worker fields mean "same as supervisor".
 *
 * Running workers are listed below the editor. alt+w opens a live view of the
 * running worker (or the last one): ←/→ switch between this session's
 * workers, Esc closes the view without stopping anything.
 */

import { spawn } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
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
	type Theme,
	truncateHead,
} from "@earendil-works/pi-coding-agent";
import {
	type Component,
	Container,
	fuzzyFilter,
	Input,
	Key,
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
// The supervisor only reads; anything that changes state goes through a worker.
const WORKER_ONLY_TOOLS = ["bash", "edit", "write"];
const SUPERVISOR_TOOLS = ["read", "grep", "find", "ls", "delegate"];
const THINKING_LEVELS = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];
// Explicit CLI choices win over the saved supervisor defaults.
const MODEL_FLAGS = ["--model", "--models", "--thinking"];
const SAME = "same as supervisor";
const VIEW_SHORTCUT = "alt+w";
const WIDGET = "supervisor-workers";
const MAX_RUNS = 20;

const WORKER_PROMPT = `You are a worker agent. A supervisor delegated this task to you; you cannot ask the user or the supervisor questions.
Do the task completely, then reply with a short report: what you changed (files), how you verified it, and anything left unresolved.
If the task is unclear or blocked, do not guess at risky changes: stop and explain what you need.`;

type ThinkingLevel = ReturnType<ExtensionAPI["getThinkingLevel"]>;

interface ModelSettings {
	model?: string;
	thinking?: string;
}

interface Config {
	supervisor?: ModelSettings;
	worker?: ModelSettings;
}

interface DelegateDetails {
	worker: string;
	turns: number;
	cost: number;
	activity: string[];
	output?: string;
}

type RunStatus = "running" | "done" | "failed" | "aborted";

// One transcript item: assistant text (error = failed turn), a tool call or a tool result.
interface Entry {
	kind: "text" | "call" | "result";
	text: string;
	tool?: string;
	error?: boolean;
}

// In-memory record of one delegate call, for the widget and the live view.
interface WorkerRun {
	id: number;
	task: string;
	details: DelegateDetails;
	status: RunStatus;
	start: number;
	end?: number;
	transcript: Entry[];
	streaming: string;
	activity?: string;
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
	// Captured by the widget factory (set when a run starts) to repaint on worker progress.
	let liveTui: TUI | undefined;

	function workerSettings(ctx: ExtensionContext) {
		const { worker = {} } = loadConfig();
		const model = worker.model ?? (ctx.model ? modelName(ctx.model) : undefined);
		return { model, thinking: worker.thinking ?? pi.getThinkingLevel() };
	}

	function updateStatus(ctx: ExtensionContext) {
		const { worker = {} } = loadConfig();
		ctx.ui.setStatus(
			"supervisor",
			worker.model || worker.thinking
				? `worker: ${worker.model ?? "same model"}:${worker.thinking ?? "same thinking"}`
				: "worker: same as supervisor",
		);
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
									run.details.worker,
									`${run.details.turns} turns`,
									`$${run.details.cost.toFixed(3)}`,
									run.activity && `→ ${run.activity}`,
								];
								const line = parts.filter(Boolean).join(" · ");
								return truncateToWidth(` ${theme.fg("accent", "●")} ${theme.fg("muted", line)}`, width);
							}),
						truncateToWidth(theme.fg("dim", `   ${VIEW_SHORTCUT} to view workers`), width),
					],
					invalidate() {},
				};
			},
			{ placement: "belowEditor" },
		);
	}

	// Full-screen live transcript of one worker run; closing it leaves the worker alone.
	function workerView(
		tui: TUI,
		theme: Theme,
		keybindings: KeybindingsManager,
		done: () => void,
		initial: WorkerRun,
	): Component & { dispose(): void } {
		let run = initial;
		let top = 0;
		let follow = true;
		let page = 1;
		let maxTop = 0;
		let cache = new WeakMap<Entry, { width: number; lines: string[] }>();
		// Keep the elapsed time moving while the worker is quiet (e.g. a long command).
		const timer = setInterval(() => run.status === "running" && tui.requestRender(), 1000);

		const entryLines = (entry: Entry, width: number): string[] => {
			const cached = cache.get(entry);
			if (cached?.width === width) return cached.lines;
			const wrap = (text: string, columns: number) => (text ? wrapTextWithAnsi(text, Math.max(1, columns)) : []);
			let lines: string[];
			if (entry.kind === "call") {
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

		const switchRun = (delta: number) => {
			run = runs[(runs.indexOf(run) + delta + runs.length) % runs.length] ?? run;
			follow = true;
		};

		return {
			// PageUp/PageDown scroll this view instead of the fullscreen transcript.
			capturesViewportInput: true,
			render(width: number): string[] {
				const height = Math.max(5, tui.terminal.rows);
				const inner = Math.max(1, width - 2);
				const header = [
					theme.fg("accent", theme.bold(`worker #${run.id}`)),
					run.details.worker,
					theme.fg(STATUS_COLOR[run.status], run.status),
					`${run.details.turns} turns`,
					`$${run.details.cost.toFixed(3)}`,
					elapsed(run),
					theme.fg("dim", `${runs.indexOf(run) + 1}/${runs.length}`),
				].join(theme.fg("dim", " · "));
				const body = [
					theme.fg("muted", "Task"),
					...wrapTextWithAnsi(clean(run.task), inner),
					"",
					...run.transcript.flatMap((entry) => entryLines(entry, inner)),
					...(run.streaming ? wrapTextWithAnsi(clean(run.streaming), inner) : []),
				];
				page = height - 4;
				maxTop = Math.max(0, body.length - page);
				top = follow ? maxTop : Math.min(top, maxTop);
				const visible = body.slice(top, top + page);
				while (visible.length < page) visible.push("");
				const hint = `↑↓ scroll · pgup/pgdn page · ←→ switch worker · esc close · ${follow ? "following" : "scrolled"}`;
				const rule = theme.fg("border", "─".repeat(inner));
				// Pad every line so the overlay fully covers the chat underneath.
				return [header, rule, ...visible, rule, theme.fg("dim", hint)].map((line) =>
					truncateToWidth(` ${line}`, width, "…", true),
				);
			},
			handleInput(data: string) {
				if (keybindings.matches(data, "tui.select.cancel")) return done();
				if (matchesKey(data, Key.left)) switchRun(-1);
				else if (matchesKey(data, Key.right) || matchesKey(data, Key.tab)) switchRun(1);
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
			dispose() {
				clearInterval(timer);
			},
		};
	}

	async function openView(ctx: ExtensionContext) {
		const run = runs.findLast((candidate) => candidate.status === "running") ?? runs.at(-1);
		if (!run) {
			ctx.ui.notify("No workers have run in this session yet", "info");
			return;
		}
		await ctx.ui.custom<void>(
			(tui, theme, keybindings, done) => workerView(tui, theme, keybindings, done, run),
			{ overlay: true, overlayOptions: { width: "100%", maxHeight: "100%", row: 0, col: 0 } },
		);
	}

	pi.on("session_start", async (event, ctx) => {
		const kept = pi.getActiveTools().filter((name) => !WORKER_ONLY_TOOLS.includes(name));
		pi.setActiveTools([...new Set([...kept, ...SUPERVISOR_TOOLS])]);
		const explicit = process.argv.some((arg) => MODEL_FLAGS.includes(arg.split("=")[0]));
		if ((event.reason === "startup" || event.reason === "new") && !explicit) await applySupervisorDefaults(ctx);
		updateStatus(ctx);
	});

	pi.registerShortcut(VIEW_SHORTCUT, {
		description: "Show the live view of delegate workers",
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
						updateStatus(ctx);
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

	pi.registerTool({
		name: "delegate",
		label: "Delegate",
		description:
			"Hand a task to a worker agent: a separate pi process that can read, edit and write files and run commands. " +
			"The worker sees none of this conversation, so the task must be self-contained. Returns the worker's final report.",
		promptSnippet: "Hand a self-contained task to a worker agent that can edit files and run commands",
		promptGuidelines: [
			"You are the supervisor in this session: you talk with the user, investigate with read-only tools, and use delegate for every change to files or the system and for running commands.",
			"Clarify ambiguous requests with the user before calling delegate.",
			"The delegate worker sees none of this conversation: give delegate a self-contained task with the goal, relevant files and findings, constraints, and how to verify the result.",
			"After delegate returns, check the worker's report (re-read changed files when it matters) and summarize for the user; call delegate again for fixes or follow-ups.",
		],
		parameters: Type.Object({
			task: Type.String({
				description: "Self-contained task: goal, context, relevant files, constraints, and how to verify",
			}),
		}),
		// Two workers editing the same tree at once would trip over each other.
		executionMode: "sequential",
		// Not callable from other tools: a codemode script calling delegate would bypass
		// sequential execution and hide the delegate calls from the transcript.
		exposure: "model-only",

		async execute(_toolCallId, params, signal, onUpdate, ctx) {
			const { model, thinking } = workerSettings(ctx);
			if (!model) throw new Error("No model selected for the worker");

			const details: DelegateDetails = { worker: `${model}:${thinking}`, turns: 0, cost: 0, activity: [] };
			let last: AssistantMessage | undefined;
			let stderr = "";
			let aborted = false;

			const run: WorkerRun = {
				id: ++runCount,
				task: params.task,
				details,
				status: "running",
				start: Date.now(),
				transcript: [],
				streaming: "",
			};
			runs.push(run);
			if (runs.length > MAX_RUNS) runs.shift();
			showWidget(ctx);
			const finish = (status: RunStatus) => {
				run.status = status;
				run.end = Date.now();
				showWidget(ctx);
				liveTui?.requestRender();
			};

			const env: NodeJS.ProcessEnv = { ...process.env, [WORKER_ENV]: "1" };
			// tmux.ts would otherwise publish the worker's state to the supervisor's pane.
			delete env.TMUX;
			delete env.TMUX_PANE;

			const [command, args] = piCommand([
				"--mode", "json", "-p", "--no-session",
				"--model", model,
				"--thinking", thinking,
				"--append-system-prompt", WORKER_PROMPT,
			]);

			const handleLine = (line: string) => {
				let event: any;
				try {
					event = JSON.parse(line);
				} catch {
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

				if (event.type !== "message_end" || event.message?.role !== "assistant") return;

				const message = event.message as AssistantMessage;
				last = message;
				details.turns++;
				details.cost += message.usage.cost.total;
				pi.appendUsage({
					kind: "subagent",
					provider: message.provider,
					model: message.model,
					usage: message.usage,
					note: "worker",
				});
				for (const part of message.content) {
					if (part.type === "toolCall") {
						details.activity.push(`${part.name} ${JSON.stringify(part.arguments).slice(0, 120)}`);
					}
				}
				onUpdate?.({ content: [{ type: "text", text: details.activity.slice(-5).join("\n") }], details });
			};

			const code = await new Promise<number | null>((resolve, reject) => {
				// The task goes through stdin: no argument size limit and no @file expansion.
				const proc = spawn(command, args, { cwd: ctx.cwd, env, stdio: ["pipe", "pipe", "pipe"] });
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
					signal?.removeEventListener("abort", kill);
					resolve(exitCode);
				});
				const kill = () => {
					aborted = true;
					proc.kill("SIGTERM");
				};
				if (signal?.aborted) kill();
				else signal?.addEventListener("abort", kill, { once: true });
				// A worker that dies before reading stdin must not crash pi with EPIPE.
				proc.stdin.on("error", () => {});
				proc.stdin.end(params.task);
			}).catch((error) => {
				finish("failed");
				throw error;
			});

			const output = last ? assistantText(last) : "";
			const failed = aborted || code !== 0 || last?.stopReason === "error" || last?.stopReason === "aborted";
			finish(aborted ? "aborted" : failed ? "failed" : "done");
			const report = failed
				? [
						aborted ? "Worker was aborted." : code !== 0 ? `Worker exited with code ${code}.` : "Worker failed.",
						last?.errorMessage,
						stderr.trim().slice(-2000),
						output && `Last output:\n${output}`,
					]
						.filter(Boolean)
						.join("\n\n")
				: output || "(worker returned no output)";

			const truncated = truncateHead(report);
			details.output = report;
			return {
				content: [
					{
						type: "text",
						text: truncated.truncated ? `${truncated.content}\n\n[Worker report truncated]` : report,
					},
				],
				details,
				isError: failed,
			};
		},

		renderCall(args, theme, context) {
			const task = (args.task ?? "").trim();
			const shown = context.expanded ? task : (task.split("\n")[0] ?? "");
			return new Text(`${theme.fg("toolTitle", theme.bold("delegate "))}${theme.fg("muted", shown)}`, 0, 0);
		},

		renderResult(result, { expanded, isPartial }, theme, context) {
			const details = result.details as DelegateDetails | undefined;
			if (!details) {
				const text = result.content[0]?.type === "text" ? result.content[0].text : "";
				return new Text(theme.fg("error", text), 0, 0);
			}

			const container = new Container();
			const stats = `${details.worker} · ${details.turns} turns · $${details.cost.toFixed(3)}`;
			container.addChild(new Text(theme.fg("dim", stats), 0, 0));

			if (isPartial) {
				const recent = details.activity.slice(-5).map((line) => `→ ${line}`);
				container.addChild(new Text(theme.fg("muted", recent.join("\n")), 0, 0));
			} else if (expanded) {
				container.addChild(new Markdown(details.output ?? "", 0, 0, getMarkdownTheme()));
			} else {
				const lines = (details.output ?? "").split("\n");
				let preview = lines.slice(0, 8).join("\n");
				if (lines.length > 8) {
					preview += `\n${theme.fg("dim", `… ${lines.length - 8} more lines`)} (${context.keyHint("app.tools.expand", "to expand")})`;
				}
				container.addChild(new Text(preview, 0, 0));
			}
			return container;
		},
	});
}
