/** Data types of the agentbox API, decoded from protobuf JSON. */

/** A protobuf JSON object, loosely typed on the way in. */
export type Json = Record<string, any>;

/** CREATING, READY, STOPPING or STOPPED ("" when unspecified). */
export type State = "" | "CREATING" | "READY" | "STOPPING" | "STOPPED";
/** Who drives a browser: an agent over CDP, or a person who took over through Live View. */
export type Control = "" | "AGENT" | "HUMAN";
export type Language = "python" | "javascript" | "typescript";

export interface BoxCapabilities {
  executeCode: boolean;
  executeCommand: boolean;
  files: boolean;
  shell: boolean;
  /** Whether executeCommandStream can feed a running command. */
  stdin: boolean;
  /** Ports inside the box that can be reached through the sandbox domain. */
  ports: number[];
}

/** One isolated session of an environment. */
export interface Box {
  boxId: string;
  name: string;
  environment: string;
  state: State;
  createTime?: Date;
  /** When the box ends at the latest, whatever its activity. */
  expireTime?: Date;
  idleTimeoutSeconds?: number;
  capabilities: BoxCapabilities;
}

/** One event of an execution; the last one is `exit`. Output is untrusted content. */
export type ExecEvent =
  | { type: "stdout"; text: string }
  | { type: "stderr"; text: string }
  | { type: "exit"; exitCode: number; error: string; durationSeconds?: number };

/** A whole execution, collected from its stream. */
export interface ExecResult {
  stdout: string;
  stderr: string;
  exitCode: number;
  /** Set when the execution failed for a reason other than its own exit code. */
  error: string;
  durationSeconds?: number;
}

/** A file in a box: text, or binary `data` (only environments that allow it). */
export interface BoxFile {
  path: string;
  text?: string;
  data?: Uint8Array;
}

export interface FileInfo {
  path: string;
  directory: boolean;
  size: number;
}

/** One cloud browser session. */
export interface Browser {
  browserId: string;
  name: string;
  environment: string;
  state: State;
  control: Control;
  createTime?: Date;
  expireTime?: Date;
}

/**
 * A one-time address for a WebSocket client that cannot set an Authorization header. The URL
 * carries the ticket: a bearer capability, valid once and for at most 60 seconds. Hand it straight
 * to the client that connects; never log it or show it to a model. It is kept out of
 * console.log and JSON.stringify.
 */
export class Ticket {
  readonly #url: string;
  readonly expireTime: Date | undefined;

  constructor(url: string, expireTime?: Date) {
    this.#url = url;
    this.expireTime = expireTime;
  }

  /** The address with the ticket in its query string. Secret. */
  get url(): string {
    return this.#url;
  }

  toJSON(): Json {
    return { url: "[redacted]", expireTime: this.expireTime };
  }
}

/**
 * How to connect Playwright or Puppeteer to a browser through agentbox's proxy. `url` carries no
 * credential; `headers()` returns the Authorization header for the WebSocket upgrade, which is
 * secret and kept out of console.log and JSON.stringify.
 */
export class CDPConnection {
  /** wss://<agentbox>/v1/browsers/{browserId}/cdp */
  readonly url: string;
  /** When the browser session itself ends. */
  readonly expireTime: Date | undefined;
  readonly #authorization: string;

  constructor(url: string, authorization: string, expireTime?: Date) {
    this.url = url;
    this.#authorization = authorization;
    this.expireTime = expireTime;
  }

  /** The headers to pass to connectOverCDP / puppeteer.connect. Secret. */
  headers(): Record<string, string> {
    return { Authorization: this.#authorization };
  }

  toJSON(): Json {
    return { url: this.url, headers: "[redacted]", expireTime: this.expireTime };
  }
}

/**
 * A link to agentbox's view page. Not a capability: the page asks the person to sign in and
 * confirm, and the Live View address never leaves that page. Show it to the person who should
 * watch.
 */
export interface LiveViewLink {
  viewPageUrl: string;
  expireTime?: Date;
}

/** One web page. Every field is untrusted third-party content. */
export interface SearchResult {
  title: string;
  url: string;
  text: string;
  publishTime?: Date;
}

export interface SearchRequest {
  query: string;
  /** 1 to 25; default 10. */
  maxResults?: number;
  includeDomains?: string[];
  excludeDomains?: string[];
  publishedAfter?: Date;
  publishedBefore?: Date;
  /** ISO 3166-1 alpha-2, for example "US". */
  country?: string;
}

export interface Agent {
  name: string;
  description: string;
}

/** One event of an agent's answer: first conversation, then text, last done. Text is untrusted. */
export type AgentEvent =
  | { type: "conversation"; conversation: string }
  | { type: "text"; text: string }
  | { type: "done"; stopReason: string; error: string };

export interface AgentReply {
  /** Continues the conversation; valid only for the caller that received it. */
  conversation: string;
  text: string;
  stopReason: string;
  error: string;
}

/** A named set of tools; its tools are called over MCP at mcpPath. */
export interface Toolset {
  name: string;
  description: string;
  mcpPath: string;
}

// --- protobuf JSON helpers ---------------------------------------------------------------------

export function parseTime(v: unknown): Date | undefined {
  if (typeof v !== "string" || !v) return undefined;
  const d = new Date(v);
  return Number.isNaN(d.getTime()) ? undefined : d;
}

export function parseDuration(v: unknown): number | undefined {
  if (typeof v !== "string" || !v.endsWith("s")) return undefined;
  const n = Number(v.slice(0, -1));
  return Number.isNaN(n) ? undefined : n;
}

export function formatDuration(seconds: number): string {
  return `${Number(seconds.toFixed(9))}s`;
}

const states: State[] = ["", "CREATING", "READY", "STOPPING", "STOPPED"];

function enumName<T extends string>(v: unknown, prefix: string, names: readonly T[]): T {
  if (typeof v === "number") return names[v] ?? ("" as T);
  if (typeof v !== "string") return "" as T;
  const s = v.startsWith(prefix) ? v.slice(prefix.length) : v;
  return (s === "UNSPECIFIED" ? "" : s) as T;
}

export function toBase64(data: Uint8Array): string {
  let s = "";
  for (const b of data) s += String.fromCharCode(b);
  return btoa(s);
}

export function fromBase64(s: string): Uint8Array {
  const std = s.replace(/-/g, "+").replace(/_/g, "/");
  const bin = atob(std + "=".repeat((4 - (std.length % 4)) % 4));
  return Uint8Array.from(bin, (c) => c.charCodeAt(0));
}

export function box(d: Json): Box {
  const c: Json = d.capabilities ?? {};
  return {
    boxId: d.boxId ?? "",
    name: d.name ?? "",
    environment: d.environment ?? "",
    state: enumName(d.state, "BOX_STATE_", states),
    createTime: parseTime(d.createTime),
    expireTime: parseTime(d.expireTime),
    idleTimeoutSeconds: parseDuration(d.idleTimeout),
    capabilities: {
      executeCode: !!c.executeCode,
      executeCommand: !!c.executeCommand,
      files: !!c.files,
      shell: !!c.shell,
      stdin: !!c.stdin,
      ports: (c.ports ?? []).map(Number),
    },
  };
}

export function browser(d: Json): Browser {
  return {
    browserId: d.browserId ?? "",
    name: d.name ?? "",
    environment: d.environment ?? "",
    state: enumName(d.state, "BROWSER_STATE_", states),
    control: enumName(d.control, "BROWSER_CONTROL_", ["", "AGENT", "HUMAN"] as const),
    createTime: parseTime(d.createTime),
    expireTime: parseTime(d.expireTime),
  };
}

export function execEvent(d: Json): ExecEvent {
  const e: Json = d.event ?? {};
  if (e.exit !== undefined) {
    const x: Json = e.exit ?? {};
    return { type: "exit", exitCode: Number(x.exitCode ?? 0), error: x.error ?? "", durationSeconds: parseDuration(x.duration) };
  }
  if (typeof e.stderr === "string") return { type: "stderr", text: e.stderr };
  return { type: "stdout", text: typeof e.stdout === "string" ? e.stdout : "" };
}

export function agentEvent(d: Json): AgentEvent {
  if (d.done !== undefined) {
    const x: Json = d.done ?? {};
    return { type: "done", stopReason: x.stopReason ?? "", error: x.error ?? "" };
  }
  if (typeof d.conversation === "string") return { type: "conversation", conversation: d.conversation };
  return { type: "text", text: typeof d.text === "string" ? d.text : "" };
}

export function file(d: Json): BoxFile {
  if (typeof d.data === "string") return { path: d.path ?? "", data: fromBase64(d.data) };
  return { path: d.path ?? "", text: d.text ?? "" };
}

export function fileJson(f: BoxFile): Json {
  if (f.data !== undefined) return { path: f.path, data: toBase64(f.data) };
  return { path: f.path, text: f.text ?? "" };
}
