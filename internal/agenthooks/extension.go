package agenthooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// configureExtension writes or deletes a file goguma owns outright.
//
// Ours is recognised by the Marker in its header, the same rule as for a line
// in a JSON config. A file at that path without it belongs to somebody else
// and is never replaced or deleted: installing refuses, removing leaves it.
func configureExtension(path, binDir string, remove bool) error {
	old, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	ours := exists && strings.Contains(string(old), Marker)
	if remove {
		if !ours {
			return nil // nothing of goguma's there
		}
		return os.Remove(path)
	}
	if exists && !ours {
		return foreignFile(path)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".goguma-tmp"
	if err := os.WriteFile(tmp, []byte(extensionSource(binDir)), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func foreignFile(path string) error {
	return fmt.Errorf("%s exists and was not written by goguma, so goguma will not replace it", path)
}

// extensionSource is the Oh My Pi extension goguma installs, for a goguma
// living in binDir.
//
// It spawns the same `goguma agent-hook` command the JSON harnesses run, with
// stdio ignored: agent-hook reads stdin to the end whenever stdin is not a
// terminal, so an inherited open pipe would hang it for ever. It never awaits
// the child and never throws, because an extension that throws can take the
// agent's whole session down with it.
//
// Each session, subagents included, holds under its own id, and a working
// session renews every five minutes on a timer as well as on every tool call,
// so a single tool call longer than goguma's fifteen-minute lease keeps the
// hold. Module state is shared by every session in the process, so all of it
// is keyed by session id.
func extensionSource(binDir string) string {
	bin, _ := json.Marshal(filepath.Join(binDir, "goguma")) // a string always marshals
	return strings.Replace(extensionTemplate, "__GOGUMA_BIN__", string(bin), 1)
}

const extensionTemplate = `// Managed by goguma (goguma agent-hook). 'goguma hooks remove omp' deletes this file; edits are overwritten.
//
// Tells goguma when an Oh My Pi session is working, so the Mac stays awake
// until it finishes and sleeps again once it has. Each session, subagents
// included, holds separately under its own id.
import { spawn } from "node:child_process";
import path from "node:path";
import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";

const GOGUMA = __GOGUMA_BIN__;

// goguma drops a hold after 15 minutes without a report. Renewing well inside
// that keeps one long tool call from losing it.
const RENEW_EVERY_MS = 5 * 60 * 1000;

type Working = { label: string; timer: unknown; ctx: any };

// Shared by every session in this process, so keyed by session id.
const working = new Map<string, Working>();

function report(event: "renew" | "stop", key: string, label: string): void {
	try {
		// stdio must be ignored: agent-hook reads a piped stdin to the end.
		const child = spawn(GOGUMA, ["agent-hook", "--event", event, "--key", key, "--label", label], {
			stdio: "ignore",
		});
		child.on("error", () => {});
		child.unref();
	} catch {}
}

function sessionId(ctx: any): string {
	try {
		return String(ctx?.sessionManager?.getSessionId?.() ?? "");
	} catch {
		return "";
	}
}

function labelFor(ctx: any): string {
	let label = path.basename(String(ctx?.cwd ?? "")) || "omp";
	if (ctx?.agent?.kind === "sub" && ctx.agent.name) label += " · " + ctx.agent.name;
	return label;
}

function hold(ctx: any): void {
	try {
		const id = sessionId(ctx);
		if (!id) return;
		let w = working.get(id);
		if (!w) {
			const label = labelFor(ctx);
			const timer = ctx.setInterval?.(() => report("renew", id, label), RENEW_EVERY_MS);
			w = { label, timer, ctx };
			working.set(id, w);
		}
		report("renew", id, w.label);
	} catch {}
}

function release(id: string, label: string): void {
	const w = working.get(id);
	working.delete(id);
	try {
		if (w?.timer !== undefined) w.ctx.clearTimer?.(w.timer);
	} catch {}
	report("stop", id, w?.label ?? label);
}

export default function gogumaAgentHook(pi: ExtensionAPI): void {
	pi.on("agent_start", (_event, ctx) => hold(ctx));
	pi.on("tool_execution_end", (_event, ctx) => hold(ctx));

	pi.on("agent_end", (event: any, ctx) => {
		try {
			// Not settled yet: a continuation is scheduled, or the agent is waiting
			// on background jobs. Keep holding; the timer keeps renewing.
			if (event?.willContinue === true || event?.awaitingAsyncWork === true) return;
			const id = sessionId(ctx);
			if (id) release(id, labelFor(ctx));
		} catch {}
	});

	pi.on("session_shutdown", (_event, ctx) => {
		try {
			// A subagent's session closing ends only its own hold; the main session
			// closing ends every hold still open in this process.
			const sub = (ctx as any)?.agent?.kind === "sub";
			const ids = sub ? [sessionId(ctx)] : [...working.keys()];
			for (const id of ids) if (working.has(id)) release(id, "");
		} catch {}
	});
}
`
