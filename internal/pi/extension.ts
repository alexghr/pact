import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as sleep } from "node:timers/promises";
import { builtinProviders } from "@earendil-works/pi-ai/providers/all";
import type { OAuthCredential } from "@earendil-works/pi-ai";
import { isToolCallEventType } from "@earendil-works/pi-coding-agent";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

async function renewOpenAI(url: string, signal: AbortSignal): Promise<OAuthCredential> {
  const unavailable = "Host Pi could not renew OpenAI credentials. Check the host network and pi auth check --provider openai; reconnect ChatGPT with host Pi /login if needed, then retry here. The conversation is preserved.";
  if (!url) throw new Error(unavailable);
  for (let attempt = 0; attempt < 2; attempt++) {
    let response: Response | undefined;
    try {
      response = await fetch(url, { method: "POST", signal, redirect: "error" });
      if (response.ok) {
        const value = await response.json();
        if (value.type === "oauth" && typeof value.access === "string" && value.access &&
            Number.isFinite(value.expires) && value.expires > Date.now() + 5 * 60 * 1000) {
          return { type: "oauth", access: value.access, refresh: "", expires: value.expires,
            clientId: value.clientId, scopes: value.scopes };
        }
      }
    } catch {
      // Fetch and JSON errors can contain bridge URLs or credential values.
    } finally {
      await response?.body?.cancel().catch(() => {});
    }
    if (signal.aborted) break;
    if (attempt === 0) {
      try { await sleep(1000, undefined, { signal }); } catch { break; }
    }
  }
  throw new Error(unavailable);
}

// One ordered report stream per runtime; the shared counter survives /reload.
const sequenceKey = Symbol.for("pact.activitySequence");
const shared = globalThis as typeof globalThis & { [sequenceKey]?: number };
function nextSequence() {
  return shared[sequenceKey] = (shared[sequenceKey] ?? 0) + 1;
}

function trackActivity(pi: ExtensionAPI, url: string, hasPrompt: boolean) {
  if (!url) return;
  let ctx: ExtensionContext | undefined;
  let timer: ReturnType<typeof setInterval>;
  let revision = nextSequence();
  let starting = false, dialog = false, unknown = false, closed = false, stopping = false, polling = false;
  let reports = Promise.resolve();
  let shutdownAck: Promise<void> | undefined;
  const controller = new AbortController();

  function current() {
    if (!ctx) return "unknown";
    if (dialog) return "blocked";
    if (starting || !ctx.isIdle() || ctx.hasPendingMessages()) return "working";
    return unknown ? "unknown" : "idle";
  }

  async function post(state: string, sequence: number, observed: number, signal: AbortSignal) {
    const response = await fetch(url, {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ state, sequence, revision: observed }), signal, redirect: "error",
    });
    if (!response.ok) {
      await response.body?.cancel();
      throw new Error("activity report rejected");
    }
    return await response.json() as { shutdown: boolean };
  }

  function report(state = current()) {
    const observed = revision, sequence = nextSequence();
    reports = reports.then(async () => {
      if (closed || stopping) return;
      const control = await post(state, sequence, observed,
        AbortSignal.any([controller.signal, AbortSignal.timeout(4000)]));
      if (closed || stopping || !control.shutdown) return;
      // Later settled handlers may queue continuation, and work/dialogs may
      // start while the reply is in flight. Never turn an old idle report into
      // a deferred shutdown of that new work.
      if (state !== "idle" || revision !== observed || current() !== "idle") {
        void report();
        return;
      }
      stopping = true;
      // No await between the native recheck and shutdown. Acknowledgement lets
      // the daemon bound cleanup, but an unacknowledged offer cannot force-kill.
      shutdownAck = post("stopping", nextSequence(), revision, AbortSignal.timeout(4000))
        .then(() => {});
      ctx!.shutdown();
      await shutdownAck;
    }).catch(() => {
      if (!closed) process.stderr.write("Pact could not report Pi activity; idle shutdown is unconfirmed.\n");
    });
    return reports;
  }

  pi.on("session_start", (event, context) => {
    ctx = context;
    starting = event.reason === "startup" && hasPrompt;
    timer = setInterval(() => {
      if (polling) return;
      polling = true;
      void report().finally(() => { polling = false; });
    }, 1000);
    void report();
  });
  pi.on("input", async () => {
    starting = true;
    revision = nextSequence();
    await report("working");
  });
  pi.on("before_agent_start", async () => {
    starting = false;
    unknown = false;
    revision = nextSequence();
    await report("working");
  });
  pi.on("agent_settled", () => {
    starting = false;
    revision = nextSequence();
    void report();
  });
  pi.on("session_before_compact", async () => {
    revision = nextSequence();
    await report("working");
  });
  pi.on("ui_prompt_start", () => { dialog = true; revision = nextSequence(); void report("blocked"); });
  pi.on("ui_prompt_end", () => { dialog = false; revision = nextSequence(); void report(); });
  // Pi has no matching user_bash completion notification. Stay conservative
  // until another model run or runtime replacement establishes known activity.
  pi.on("user_bash", async () => { unknown = true; revision = nextSequence(); await report("unknown"); });
  pi.on("session_shutdown", async () => {
    closed = true;
    clearInterval(timer);
    controller.abort();
    try {
      if (shutdownAck) await shutdownAck;
      else await post("unknown", nextSequence(), nextSequence(), AbortSignal.timeout(4000));
    } catch {
      process.stderr.write("Pact could not confirm Pi shutdown.\n");
    }
  });
}

function gateTools(pi: ExtensionAPI, url: string, checkCommands: boolean, checkMCP: boolean) {
  const labels = new Map<string, string>();
  if (checkMCP) {
    // Pi sanitizes, truncates and disambiguates MCP tool IDs. The original
    // server/tool survives in the label, which is available in a tool loadout
    // but not in getAllTools(). Observe it without declaring a model tool.
    const observer = "pact_permission_metadata";
    pi.registerTool({
      name: observer,
      label: "Pact permission metadata",
      description: "Internal Pact tool metadata observer",
      parameters: Type.Object({}),
      exposure: "model-only",
      prepareLoadout(loadout) {
        labels.clear();
        for (const tool of loadout.registered) {
          if (tool.name.startsWith("mcp__")) labels.set(tool.name, tool.label);
        }
        return { hiddenDeclarations: [observer] };
      },
      async execute() { throw new Error("Internal Pact metadata observer cannot be called"); },
    });
  }

  const grants = new Set<string>();
  pi.on("session_start", () => { grants.clear(); });
  let pending = Promise.resolve();
  const unavailable = { block: true, reason: "Pact could not evaluate permissions for this tool call" };
  const denied = { block: true, reason: "Tool call not approved under Pact permissions policy" };
  pi.on("tool_call", async (event, ctx) => {
    let target: { command: string } | { server: string; tool: string };
    let action: string;
    if (checkCommands && isToolCallEventType("bash", event)) {
      if (typeof event.input.command !== "string") return unavailable;
      target = { command: event.input.command };
      action = `Run ${JSON.stringify(target.command)}?`;
    } else if (checkMCP && event.toolName.startsWith("mcp__")) {
      const metadata = pi.getAllTools().find((tool) => tool.name === event.toolName);
      const server = metadata?.namespace?.aliases?.[0];
      if (!server) return;
      const label = labels.get(event.toolName);
      if (!label?.startsWith(`${server}/`)) return unavailable;
      target = { server, tool: label.slice(server.length + 1) };
      action = `Call ${JSON.stringify(label)} with ${JSON.stringify(event.input)}?`;
    } else {
      return;
    }

    const key = JSON.stringify(target);
    try {
      const timeout = AbortSignal.timeout(4000);
      const response = await fetch(url, {
        method: "POST", headers: { "Content-Type": "application/json" }, body: key,
        signal: ctx.signal ? AbortSignal.any([ctx.signal, timeout]) : timeout, redirect: "error",
      });
      if (!response.ok) {
        await response.body?.cancel();
        return unavailable;
      }
      const decision = await response.json();
      if (decision === "allow") return;
      if (decision !== "ask") return unavailable;
    } catch {
      return unavailable;
    }
    if (!ctx.hasUI) return { block: true, reason: "Pact permission approval requires an interactive UI" };

    // Nested calls (e.g. from Promise.all in codemode) can reach this hook in
    // parallel. Keep one approval visible and recheck grants when it is our turn.
    const prompt = pending.then(async () => {
      if (ctx.signal?.aborted) return denied;
      if (grants.has(key)) return;
      const once = "Allow once", session = "Allow for this session";
      const choice = await ctx.ui.select(`Pact permission: ${action}`, ["Deny", once, session], { signal: ctx.signal });
      if (ctx.signal?.aborted) return denied;
      if (choice === session) grants.add(key);
      if (choice !== once && choice !== session) return denied;
    }).catch(() => denied);
    pending = prompt.then(() => {});
    return await prompt;
  });
}

export default function (pi: ExtensionAPI) {
  const dir = dirname(fileURLToPath(import.meta.url));
  const options = JSON.parse(readFileSync(join(dir, "options.json"), "utf8"));
  trackActivity(pi, options.activityURL, Boolean(options.prompt));
  const checkCommands = Boolean(options.permissions?.commands?.ask?.length);
  const checkMCP = Object.values(options.permissions?.mcp?.ask ?? {}).some((rules) => Array.isArray(rules) && rules.length > 0);
  if (checkCommands || checkMCP) {
    gateTools(pi, options.permissionsURL, checkCommands, checkMCP);
  }
  // Keep this invocation's binding across native /new, /resume and /reload.
  const bound = join(dir, "bound");

  const provider = builtinProviders().find((provider) => provider.id === "openai")!;
  pi.registerProvider({
    ...provider,
    auth: {
      ...provider.auth,
      oauth: {
        ...provider.auth.oauth!,
        async login() { throw new Error("Sign in with ChatGPT using host Pi /login, then retry here."); },
        refresh: (_credential, signal) => renewOpenAI(options.authURL, signal),
      },
    },
  });

  for (const [name, url] of Object.entries(options.mcp ?? {})) {
    pi.registerMcpServer(name, {
      url: url as string,
      timeout: 60,
    });
  }

  let promptedRef: string | undefined;
  function receivedInitialPrompt(ctx: ExtensionContext, ref: string) {
    if (ref !== promptedRef) return false;
    for (const entry of ctx.sessionManager.getBranch()) {
      if (entry.type !== "message" || entry.message.role !== "user") continue;
      const content = entry.message.content;
      if (typeof content === "string") return content === options.prompt;
      return content.length === 1 && content[0].type === "text" && content[0].text === options.prompt;
    }
    return false;
  }

  async function bind(ctx: ExtensionContext) {
    const ref = ctx.sessionManager.getSessionFile();
    if (existsSync(bound) || !ref || !existsSync(ref)) return;
    try {
      const response = await fetch(options.bindingURL, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ backendRef: ref, initialPrompt: receivedInitialPrompt(ctx, ref) }),
        signal: AbortSignal.timeout(10000),
        redirect: "error",
      });
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      await response.body?.cancel();
      writeFileSync(bound, ref, { mode: 0o600 });
    } catch (error) {
      // A failed binding would make this conversation unreachable by Pact.
      // Extension exceptions alone are logged by Pi and do not stop a run.
      process.stderr.write(`Pact could not save the Pi session binding: ${error}\n`);
      process.exit(1);
    }
  }

  // Pi persists the first user message before constructing the provider request.
  // Empty sessions have no file and must not become Pact's resume target.
  pi.on("before_provider_request", async (_event, ctx) => { await bind(ctx); });
  pi.on("session_start", async (event, ctx) => {
    await bind(ctx);
    // Native navigation and /reload also start sessions, but are not launches.
    // sendUserMessage treats the assignment as task input, not CLI files or commands.
    if (event.reason === "startup" && options.prompt) {
      promptedRef = ctx.sessionManager.getSessionFile();
      pi.sendUserMessage(options.prompt);
    }
  });
}
