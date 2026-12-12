/**
 * Supervisor Extension
 *
 * Every session runs as a supervisor: it talks to the user, reads code to
 * gather context, and hands every change to a worker through `delegate`.
 * The worker is a separate `pi` process with the normal tools and none of
 * this conversation, so the supervisor has to put all it needs in the task.
 *
 * Supervisor model and thinking level: pi's own /model and thinking controls
 * (defaults from settings.json). Worker model and thinking level: /worker,
 * saved to ~/.pi/agent/supervisor.json; unset means "same as supervisor".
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
	truncateHead,
} from "@earendil-works/pi-coding-agent";
import { Container, Markdown, Text } from "@earendil-works/pi-tui";
import { Type } from "typebox";

// Set in the worker's environment so this extension stays out of its way.
const WORKER_ENV = "PI_SUPERVISOR_WORKER";
// The supervisor only reads; anything that changes state goes through a worker.
const WORKER_ONLY_TOOLS = ["bash", "edit", "write"];
const SUPERVISOR_TOOLS = ["read", "grep", "find", "ls", "delegate"];
const THINKING_LEVELS = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];

const WORKER_PROMPT = `You are a worker agent. A supervisor delegated this task to you; you cannot ask the user or the supervisor questions.
Do the task completely, then reply with a short report: what you changed (files), how you verified it, and anything left unresolved.
If the task is unclear or blocked, do not guess at risky changes: stop and explain what you need.`;

interface WorkerConfig {
	model?: string;
	thinking?: string;
}

interface DelegateDetails {
	worker: string;
	turns: number;
	cost: number;
	activity: string[];
	output?: string;
}

const configPath = () => join(getAgentDir(), "supervisor.json");

function loadConfig(): WorkerConfig {
	try {
		return JSON.parse(readFileSync(configPath(), "utf8"));
	} catch {
		return {};
	}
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

export default function (pi: ExtensionAPI) {
	if (process.env[WORKER_ENV]) return;

	function workerSettings(ctx: ExtensionContext) {
		const config = loadConfig();
		const model = config.model ?? (ctx.model ? `${ctx.model.provider}/${ctx.model.id}` : undefined);
		return { model, thinking: config.thinking ?? pi.getThinkingLevel() };
	}

	function updateStatus(ctx: ExtensionContext) {
		const config = loadConfig();
		ctx.ui.setStatus(
			"supervisor",
			config.model ? `worker: ${config.model}:${config.thinking}` : "worker: same as supervisor",
		);
	}

	pi.on("session_start", (_event, ctx) => {
		const kept = pi.getActiveTools().filter((name) => !WORKER_ONLY_TOOLS.includes(name));
		pi.setActiveTools([...new Set([...kept, ...SUPERVISOR_TOOLS])]);
		updateStatus(ctx);
	});

	pi.registerCommand("worker", {
		description: "Choose the worker model and thinking level",
		handler: async (_args, ctx) => {
			const same = "Same as supervisor";
			const models = ctx.scopedModels.length
				? ctx.scopedModels.map((scoped) => scoped.model)
				: ctx.modelRegistry.getAvailable();
			const model = await ctx.ui.select("Worker model", [
				same,
				...models.map((m) => `${m.provider}/${m.id}`),
			]);
			if (!model) return;

			let config: WorkerConfig = {};
			if (model !== same) {
				const thinking = await ctx.ui.select("Worker thinking level", THINKING_LEVELS);
				if (!thinking) return;
				config = { model, thinking };
			}
			writeFileSync(configPath(), `${JSON.stringify(config, null, 2)}\n`);
			updateStatus(ctx);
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

		async execute(_toolCallId, params, signal, onUpdate, ctx) {
			const { model, thinking } = workerSettings(ctx);
			if (!model) throw new Error("No model selected for the worker");

			const details: DelegateDetails = { worker: `${model}:${thinking}`, turns: 0, cost: 0, activity: [] };
			let last: AssistantMessage | undefined;
			let stderr = "";
			let aborted = false;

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
			});

			const output = last ? assistantText(last) : "";
			const failed = aborted || code !== 0 || last?.stopReason === "error" || last?.stopReason === "aborted";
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
