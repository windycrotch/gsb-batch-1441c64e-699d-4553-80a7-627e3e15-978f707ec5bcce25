import type {
	ExtensionContext,
	ToolCallEvent,
	ToolCallEventResult,
	ToolResultEvent,
	ToolResultEventResult,
} from "@earendil-works/pi-coding-agent";
import { run } from "./qbitvault.js";

/**
 * Output and write guard (odd/tasks/output-guard.md S6). The built-in tools' output is redacted for every
 * stored value by `qbit-vault hook post-bash|post-read --host pi`, and a file write or edit that carries
 * one is blocked by `hook pre-write --host pi`. The extension never holds a value beyond one call: the
 * event goes to the binary over stdin only, and what it prints is the only thing shown.
 *
 * Fail mode (S2): no binary means no vault, so everything passes. A binary that is there but cannot
 * answer in time, crashes or answers something unexpected withholds the output / blocks the edit,
 * with a fixed reason; the reason never comes from an error text.
 */

const GUARD_TIMEOUT_MS = 30_000;
// A tool result can carry up to 1 MiB of structuredContent next to the content; the answer holds both.
const MAX_ANSWER_BYTES = 16 * 1024 * 1024;

const SHELL_TOOLS = new Set(["bash", "powershell"]);
const READ_TOOLS = new Set(["read", "grep", "find", "ls"]);

export const withheldText = (reason: string) => `output withheld: qbit-vault could not check it for secrets (${reason})`;
export const uncheckedEditText = (reason: string) => `qbit-vault could not check this edit for secrets (${reason})`;

type Reason = "timeout" | "internal error";
type Verdict = { kind: "pass" } | { kind: "answer"; json: Record<string, unknown> } | { kind: "failed"; reason: Reason };

function isRecord(v: unknown): v is Record<string, unknown> {
	return typeof v === "object" && v !== null && !Array.isArray(v);
}

/** Runs one hook and reduces what happened to pass, the parsed answer, or a failure with a fixed reason. */
async function check(sub: string, event: unknown, ctx: ExtensionContext, timeoutMs: number): Promise<Verdict> {
	const result = await run(["hook", sub, "--host", "pi"], {
		stdin: JSON.stringify(event),
		timeoutMs,
		cwd: ctx.cwd,
		maxOutputBytes: MAX_ANSWER_BYTES,
	});
	if (result.kind === "not_installed") return { kind: "pass" };
	if (result.kind === "timeout") return { kind: "failed", reason: "timeout" };
	if (result.kind === "failed_to_start") return { kind: "failed", reason: "internal error" };
	if (result.code !== 0 || result.text === undefined) return { kind: "failed", reason: "internal error" };
	if (result.text.trim() === "") return { kind: "pass" };
	if (!isRecord(result.json)) return { kind: "failed", reason: "internal error" };
	return { kind: "answer", json: result.json };
}

function specific(json: Record<string, unknown>): Record<string, unknown> | undefined {
	return isRecord(json.hookSpecificOutput) ? json.hookSpecificOutput : undefined;
}

function isText(block: { type: string }): block is { type: "text"; text: string } {
	return block.type === "text" && typeof (block as { text?: unknown }).text === "string";
}

type Content = ToolResultEvent["content"];

/** The text blocks replaced by one block holding `text`, at the place of the first; images stay. */
function withText(content: Content, text: string): Content {
	const out: Content = [];
	let placed = false;
	for (const block of content) {
		if (!isText(block)) {
			out.push(block);
		} else if (!placed) {
			placed = true;
			out.push({ type: "text", text });
		}
	}
	if (!placed) out.unshift({ type: "text", text });
	return out;
}

export type Guard = {
	onToolResult(event: ToolResultEvent, ctx: ExtensionContext): Promise<ToolResultEventResult | undefined>;
	onToolCall(event: ToolCallEvent, ctx: ExtensionContext): Promise<ToolCallEventResult | undefined>;
};

export function createGuard(options: { timeoutMs?: number } = {}): Guard {
	const timeoutMs = options.timeoutMs ?? GUARD_TIMEOUT_MS;

	// Dropping structuredContent (not returning it) is deliberate: Pi removes it when `content` is replaced,
	// and the copy the binary checked is not kept, so no unredacted copy can reach the model.
	const replaced = (content: Content, text: string): ToolResultEventResult => ({ content: withText(content, text) });

	async function onToolResult(event: ToolResultEvent, ctx: ExtensionContext) {
		const sub = SHELL_TOOLS.has(event.toolName) ? "post-bash" : READ_TOOLS.has(event.toolName) ? "post-read" : undefined;
		if (sub === undefined) return undefined;
		try {
			const texts = event.content.filter(isText).map((b) => b.text);
			const structured = event.structuredContent;
			if (texts.every((t) => t === "") && structured === undefined) return undefined;

			const stdout = texts.join("\n");
			const verdict = await check(
				sub,
				{
					hook_event_name: "PostToolUse",
					tool_name: event.toolName,
					cwd: ctx.cwd,
					tool_response: structured === undefined ? { stdout } : { stdout, structuredContent: structured },
				},
				ctx,
				timeoutMs,
			);
			if (verdict.kind === "pass") return undefined;
			if (verdict.kind === "failed") return replaced(event.content, withheldText(verdict.reason));

			const updated = specific(verdict.json)?.updatedToolOutput;
			if (isRecord(updated) && typeof updated.stdout === "string") return replaced(event.content, updated.stdout);
			return replaced(event.content, withheldText("internal error"));
		} catch {
			// A handler that throws is skipped by Pi, which would let the output through. The content may be
			// what threw, so the replacement does not read it.
			return { content: [{ type: "text" as const, text: withheldText("internal error") }] };
		}
	}

	async function onToolCall(event: ToolCallEvent, ctx: ExtensionContext) {
		const block = (reason: string): ToolCallEventResult => ({ block: true, reason });
		try {
			const edited = writtenStrings(event);
			// The file name is written to disk too.
			const input: unknown = event.input;
			const path = isRecord(input) && typeof input.path === "string" ? input.path : "";
			if (edited === undefined || (path === "" && edited.every((s) => s === ""))) return undefined;
			const verdict = await check(
				"pre-write",
				{
					hook_event_name: "PreToolUse",
					tool_name: event.toolName,
					cwd: ctx.cwd,
					tool_input:
						event.toolName === "write"
							? { path, content: edited[0] }
							: { path, edits: edited.map((newText) => ({ newText })) },
				},
				ctx,
				timeoutMs,
			);
			if (verdict.kind === "pass") return undefined;
			if (verdict.kind === "failed") return block(uncheckedEditText(verdict.reason));
			const out = specific(verdict.json);
			if (out?.permissionDecision === "deny" && typeof out.permissionDecisionReason === "string") {
				return block(out.permissionDecisionReason);
			}
			return block(uncheckedEditText("internal error"));
		} catch {
			return block(uncheckedEditText("internal error"));
		}
	}

	return { onToolResult, onToolCall };
}

/** The new text of one edit entry; a bare string is taken as written text. A wrong shape throws (fail closed). */
function editTexts(entry: unknown): string[] {
	if (typeof entry === "string") return [entry];
	if (isRecord(entry)) {
		if (typeof entry.newText === "string") return [entry.newText];
		// No new text is nothing to write; any other value is a shape we cannot check.
		if (entry.newText === undefined) return [];
		throw new Error("unsupported newText");
	}
	throw new Error("unsupported edit entry");
}

/** `edits` in any form Pi's edit tool normalizes: an array, one object, or a JSON string of either. */
function editsTexts(edits: unknown): string[] {
	if (Array.isArray(edits)) return edits.flatMap(editTexts);
	if (typeof edits === "string") {
		let parsed: unknown;
		try {
			parsed = JSON.parse(edits);
		} catch {
			return [edits]; // not JSON: the raw string itself is checked as written text
		}
		if (Array.isArray(parsed)) return parsed.flatMap(editTexts);
		if (isRecord(parsed)) return editTexts(parsed);
		return [edits];
	}
	if (isRecord(edits)) return editTexts(edits);
	throw new Error("unsupported edits shape");
}

/**
 * What a write or edit would put in a file: [content] or every edit's newText, from every input form
 * (the guard may see Pi's raw, un-normalized input). Other tools: undefined. A malformed shape throws,
 * which onToolCall turns into a block.
 */
function writtenStrings(event: ToolCallEvent): string[] | undefined {
	const input: unknown = event.input;
	if (!isRecord(input)) return undefined;
	if (event.toolName === "write") return typeof input.content === "string" ? [input.content] : undefined;
	if (event.toolName === "edit") {
		const out: string[] = [];
		if (input.edits !== undefined) out.push(...editsTexts(input.edits));
		if (typeof input.newText === "string") out.push(input.newText); // legacy top-level form
		else if (input.newText !== undefined) throw new Error("unsupported newText");
		return out;
	}
	return undefined;
}
