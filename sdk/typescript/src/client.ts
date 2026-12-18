import { envelope, frames } from "./connect.ts";
import { AgentboxError, StreamIncompleteError, UnavailableError, errorFromResponse } from "./errors.ts";
import { CommandStream, Shell, type WebSocketConstructor, WsCall } from "./streams.ts";
import { type TokenProvider, bearer } from "./tokens.ts";
import {
  type Agent,
  type AgentEvent,
  type AgentReply,
  type Box,
  type BoxFile,
  type Browser,
  CDPConnection,
  type ExecEvent,
  type ExecResult,
  type FileInfo,
  type Json,
  type Language,
  type LiveViewLink,
  type SearchRequest,
  type SearchResult,
  Ticket,
  type Toolset,
  agentEvent,
  box,
  browser,
  execEvent,
  file,
  fileJson,
  formatDuration,
  parseTime,
} from "./types.ts";

export const VERSION = "0.1.0";

const MAX_RETRY_WAIT_SECONDS = 30;

export interface ClientOptions {
  /** The fetch implementation (default: globalThis.fetch). */
  fetch?: typeof fetch;
  /**
   * How many times a *named* createBox / startBrowser answered with UnavailableError is retried.
   * Default 3. Nothing else is retried, executions in particular.
   */
  createRetries?: number;
  /** Allow http:// on a host other than localhost. The token is then sent unencrypted. */
  allowInsecureHttp?: boolean;
  /**
   * The WebSocket implementation for shell and executeCommandStream (default:
   * globalThis.WebSocket, which browsers and Node 22+ have).
   */
  WebSocket?: WebSocketConstructor;
}

/** Per-call options. */
export interface CallOptions {
  signal?: AbortSignal;
}

/** The events of one stream. Iterate it with `for await`, or call `collect()`. Never retried. */
class EventStream<E> implements AsyncIterable<E> {
  readonly #source: AsyncGenerator<Json>;
  readonly #decode: (d: Json) => E;

  constructor(source: AsyncGenerator<Json>, decode: (d: Json) => E) {
    this.#source = source;
    this.#decode = decode;
  }

  async *[Symbol.asyncIterator](): AsyncIterator<E> {
    for await (const msg of this.#source) yield this.#decode(msg);
  }

  /** Stop reading and release the connection. */
  async cancel(): Promise<void> {
    await this.#source.return(undefined);
  }
}

/** The events of one execution. */
export class ExecStream extends EventStream<ExecEvent> {
  /** Read the whole execution. Throws StreamIncompleteError if it never exited. */
  async collect(): Promise<ExecResult> {
    let stdout = "";
    let stderr = "";
    let exit: Extract<ExecEvent, { type: "exit" }> | undefined;
    for await (const e of this) {
      if (e.type === "stdout") stdout += e.text;
      else if (e.type === "stderr") stderr += e.text;
      else exit = e;
    }
    if (!exit) throw new StreamIncompleteError("the execution ended without an exit event; its result is unknown");
    return { stdout, stderr, exitCode: exit.exitCode, error: exit.error, durationSeconds: exit.durationSeconds };
  }
}

/** The events of one agent invocation. */
export class AgentStream extends EventStream<AgentEvent> {
  async collect(): Promise<AgentReply> {
    let conversation = "";
    let text = "";
    let done: Extract<AgentEvent, { type: "done" }> | undefined;
    for await (const e of this) {
      if (e.type === "conversation") conversation = e.conversation;
      else if (e.type === "text") text += e.text;
      else done = e;
    }
    if (!done) throw new StreamIncompleteError("the agent's answer ended without a done event; its result is unknown");
    return { conversation, text, stopReason: done.stopReason, error: done.error };
  }
}

function checkBaseUrl(baseUrl: string, allowInsecureHttp: boolean): string {
  let u: URL;
  try {
    u = new URL(baseUrl);
  } catch {
    throw new TypeError("agentbox: invalid base URL");
  }
  if (u.search || u.hash || u.username || u.password) {
    throw new TypeError("agentbox: the base URL must not have a query, a fragment or user info");
  }
  const loopback = u.hostname === "localhost" || u.hostname === "[::1]" || /^127\.\d+\.\d+\.\d+$/.test(u.hostname);
  if (u.protocol !== "https:" && !(u.protocol === "http:" && (loopback || allowInsecureHttp))) {
    throw new TypeError("agentbox: the base URL must use https (http is allowed for localhost only)");
  }
  return baseUrl.replace(/\/+$/, "");
}

function sleep(seconds: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(resolve, seconds * 1000);
    signal?.addEventListener("abort", () => {
      clearTimeout(t);
      reject(signal.reason);
    });
  });
}

function dropEmpty(o: Json): Json {
  return Object.fromEntries(
    Object.entries(o).filter(([, v]) => v !== undefined && v !== "" && !(Array.isArray(v) && v.length === 0)),
  );
}

const languages: Record<Language, string> = {
  python: "LANGUAGE_PYTHON",
  javascript: "LANGUAGE_JAVASCRIPT",
  typescript: "LANGUAGE_TYPESCRIPT",
};

/**
 * A client for one agentbox deployment. It asks the token provider for an access token on every
 * request and sends it as "Authorization: Bearer". It identifies nobody: whoever the token names
 * is the caller.
 */
export class AgentboxClient {
  readonly baseUrl: string;
  readonly #token: TokenProvider;
  readonly #fetch: typeof fetch;
  readonly #createRetries: number;
  readonly #webSocket: WebSocketConstructor | undefined;

  constructor(baseUrl: string, token: TokenProvider, options: ClientOptions = {}) {
    if (typeof token !== "function") throw new TypeError("agentbox: a token provider is required");
    this.baseUrl = checkBaseUrl(baseUrl, options.allowInsecureHttp ?? false);
    this.#token = token;
    this.#fetch = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.#createRetries = Math.max(options.createRetries ?? 3, 0);
    this.#webSocket = options.WebSocket ?? (globalThis as { WebSocket?: WebSocketConstructor }).WebSocket;
  }

  async #post(service: string, method: string, body: BodyInit, contentType: string, signal?: AbortSignal) {
    const headers: Record<string, string> = {
      Authorization: await bearer(this.#token),
      "Content-Type": contentType,
      "Connect-Protocol-Version": "1",
    };
    // Browsers do not let a page set User-Agent.
    if (typeof (globalThis as { document?: unknown }).document === "undefined") {
      headers["User-Agent"] = `agentbox-typescript/${VERSION}`;
    }
    const response = await this.#fetch(`${this.baseUrl}/agentbox.v1.${service}/${method}`, {
      method: "POST",
      headers,
      body,
      signal,
      redirect: "error",
    });
    if (response.status !== 200) {
      const text = await response.text().catch(() => "");
      throw errorFromResponse(response.status, response.headers, text.slice(0, 64 << 10));
    }
    return response;
  }

  async #unary(service: string, method: string, body: Json, opts?: CallOptions, namedCreate = false): Promise<Json> {
    for (let attempt = 0; ; attempt++) {
      try {
        const response = await this.#post(service, method, JSON.stringify(body), "application/json", opts?.signal);
        const text = await response.text();
        try {
          return text ? (JSON.parse(text) as Json) : {};
        } catch {
          throw new AgentboxError("unknown", `${method}: the response is not JSON`, 200);
        }
      } catch (err) {
        if (!(err instanceof UnavailableError) || !namedCreate || attempt >= this.#createRetries) throw err;
        const wait = Math.min(err.retryAfterSeconds || 2 ** attempt, MAX_RETRY_WAIT_SECONDS);
        await sleep(wait, opts?.signal);
      }
    }
  }

  async #stream(service: string, method: string, body: Json, opts?: CallOptions): Promise<AsyncGenerator<Json>> {
    const response = await this.#post(service, method, envelope(body), "application/connect+json", opts?.signal);
    if (!response.body) throw new StreamIncompleteError();
    return frames(response.body);
  }

  async #call(method: string, first: Json, opts?: CallOptions): Promise<WsCall> {
    if (!this.#webSocket) throw new TypeError("agentbox: no WebSocket in this runtime; pass one in ClientOptions");
    return WsCall.open(this.#webSocket, this.baseUrl, method, await bearer(this.#token), first, opts?.signal);
  }

  // Boxes

  /** Create a box in an admin-defined environment. With `name` the call is safe to retry. */
  async createBox(
    req: { environment?: string; name?: string; idleTimeoutSeconds?: number } = {},
    opts?: CallOptions,
  ): Promise<Box> {
    const body = dropEmpty({ environment: req.environment ?? "code", name: req.name });
    if (req.idleTimeoutSeconds !== undefined) body.idleTimeout = formatDuration(req.idleTimeoutSeconds);
    return box(needs(await this.#unary("BoxService", "CreateBox", body, opts, !!req.name), "box"));
  }

  async getBox(boxId: string, opts?: CallOptions): Promise<Box> {
    return box(needs(await this.#unary("BoxService", "GetBox", { boxId }, opts), "box"));
  }

  async listBoxes(opts?: CallOptions): Promise<Box[]> {
    return ((await this.#unary("BoxService", "ListBoxes", {}, opts)).boxes ?? []).map(box);
  }

  async stopBox(boxId: string, opts?: CallOptions): Promise<Box> {
    return box(needs(await this.#unary("BoxService", "StopBox", { boxId }, opts), "box"));
  }

  /** Run code in the box's interpreter and stream its output. Never retried. */
  async executeCode(
    boxId: string,
    req: { code: string; language?: Language; clearContext?: boolean },
    opts?: CallOptions,
  ): Promise<ExecStream> {
    const language = languages[req.language ?? "python"];
    if (!language) throw new TypeError("agentbox: language must be python, javascript or typescript");
    const body: Json = { boxId, language, code: req.code };
    if (req.clearContext) body.clearContext = true;
    return new ExecStream(await this.#stream("BoxService", "ExecuteCode", body, opts), execEvent);
  }

  /** Run a shell command in the box and stream its output. Never retried. */
  async executeCommand(
    boxId: string,
    req: { command: string; timeoutSeconds?: number },
    opts?: CallOptions,
  ): Promise<ExecStream> {
    const body: Json = { boxId, command: req.command };
    if (req.timeoutSeconds !== undefined) body.timeout = formatDuration(req.timeoutSeconds);
    return new ExecStream(await this.#stream("BoxService", "ExecuteCommand", body, opts), execEvent);
  }

  async writeFiles(boxId: string, files: BoxFile[], opts?: CallOptions): Promise<void> {
    await this.#unary("BoxService", "WriteFiles", { boxId, files: files.map(fileJson) }, opts);
  }

  /** Read files. Their content is untrusted. */
  async readFiles(boxId: string, paths: string[], opts?: CallOptions): Promise<BoxFile[]> {
    return ((await this.#unary("BoxService", "ReadFiles", { boxId, paths }, opts)).files ?? []).map(file);
  }

  async listFiles(boxId: string, path = "", opts?: CallOptions): Promise<FileInfo[]> {
    const d = await this.#unary("BoxService", "ListFiles", dropEmpty({ boxId, path }), opts);
    return (d.files ?? []).map((f: Json) => ({ path: f.path ?? "", directory: !!f.directory, size: Number(f.size ?? 0) }));
  }

  async removeFiles(boxId: string, paths: string[], opts?: CallOptions): Promise<void> {
    await this.#unary("BoxService", "RemoveFiles", { boxId, paths }, opts);
  }

  /**
   * Run a shell command and feed its standard input while it runs. Never retried. `opts.signal`
   * bounds the whole call. Only environments with the `stdin` capability take it; the others end
   * the stream with FailedPreconditionError (see isStdinNotSupported): use executeCommand.
   */
  async executeCommandStream(
    boxId: string,
    req: { command: string; timeoutSeconds?: number },
    opts?: CallOptions,
  ): Promise<CommandStream> {
    const start: Json = { boxId, command: req.command };
    if (req.timeoutSeconds !== undefined) start.timeout = formatDuration(req.timeoutSeconds);
    return new CommandStream(await this.#call("ExecuteCommandStream", { start }, opts));
  }

  /** Open the interactive shell of the box. `opts.signal` bounds the whole session. */
  async shell(boxId: string, size: { cols?: number; rows?: number } = {}, opts?: CallOptions): Promise<Shell> {
    const start: Json = { boxId };
    if (size.cols || size.rows) start.size = { cols: size.cols ?? 0, rows: size.rows ?? 0 };
    return new Shell(await this.#call("Shell", { start }, opts));
  }

  /** A one-time ticket for a WebSocket client that cannot set headers, to reach a port of the box. */
  async createBoxTicket(boxId: string, port: number, opts?: CallOptions): Promise<Ticket> {
    const body: Json = { boxId, purpose: "BOX_TICKET_PURPOSE_PORT", port };
    const d = await this.#unary("BoxService", "CreateBoxTicket", body, opts);
    return new Ticket(d.url ?? "", parseTime(d.expireTime));
  }

  // Browsers

  async startBrowser(req: { environment?: string; name?: string; profile?: string } = {}, opts?: CallOptions): Promise<Browser> {
    const body = dropEmpty({ environment: req.environment, name: req.name, profile: req.profile });
    return browser(needs(await this.#unary("BrowserService", "StartBrowser", body, opts, !!req.name), "browser"));
  }

  async getBrowser(browserId: string, opts?: CallOptions): Promise<Browser> {
    return browser(needs(await this.#unary("BrowserService", "GetBrowser", { browserId }, opts), "browser"));
  }

  async listBrowsers(opts?: CallOptions): Promise<Browser[]> {
    return ((await this.#unary("BrowserService", "ListBrowsers", {}, opts)).browsers ?? []).map(browser);
  }

  /** Stop the browser; with saveProfile, save its cookies and local storage first. */
  async stopBrowser(browserId: string, req: { saveProfile?: string } = {}, opts?: CallOptions): Promise<Browser> {
    const body = dropEmpty({ browserId, saveProfile: req.saveProfile });
    return browser(needs(await this.#unary("BrowserService", "StopBrowser", body, opts), "browser"));
  }

  /** The CDP proxy address and the headers to send with the WebSocket upgrade. */
  async connectBrowser(browserId: string, opts?: CallOptions): Promise<CDPConnection> {
    const d = await this.#unary("BrowserService", "ConnectBrowser", { browserId }, opts);
    return new CDPConnection(d.cdpUrl ?? "", await bearer(this.#token), parseTime(d.expireTime));
  }

  /** A one-time CDP address for a client that cannot set an Authorization header. */
  async createBrowserTicket(browserId: string, opts?: CallOptions): Promise<Ticket> {
    const d = await this.#unary("BrowserService", "CreateBrowserTicket", { browserId }, opts);
    return new Ticket(d.cdpUrl ?? "", parseTime(d.expireTime));
  }

  /** Request a view of the browser for a person; returns the view page link. */
  async requestLiveView(browserId: string, opts?: CallOptions): Promise<LiveViewLink> {
    const d = await this.#unary("BrowserService", "RequestLiveView", { browserId }, opts);
    return { viewPageUrl: d.viewPageUrl ?? "", expireTime: parseTime(d.expireTime) };
  }

  // Search, agents, toolsets

  /** Search the web. Results are untrusted third-party content. */
  async search(req: SearchRequest, opts?: CallOptions): Promise<SearchResult[]> {
    const body = dropEmpty({
      query: req.query,
      maxResults: req.maxResults,
      includeDomains: req.includeDomains,
      excludeDomains: req.excludeDomains,
      publishedAfter: req.publishedAfter?.toISOString(),
      publishedBefore: req.publishedBefore?.toISOString(),
      country: req.country,
    });
    const d = await this.#unary("SearchService", "Search", body, opts);
    return (d.results ?? []).map((r: Json) => ({
      title: r.title ?? "",
      url: r.url ?? "",
      text: r.text ?? "",
      publishTime: parseTime(r.publishTime),
    }));
  }

  async listAgents(opts?: CallOptions): Promise<Agent[]> {
    const d = await this.#unary("AgentService", "ListAgents", {}, opts);
    return (d.agents ?? []).map((a: Json) => ({ name: a.name ?? "", description: a.description ?? "" }));
  }

  /** Send one message to a managed agent and stream its answer. Never retried. */
  async invokeAgent(name: string, req: { message: string; conversation?: string }, opts?: CallOptions): Promise<AgentStream> {
    const body = dropEmpty({ name, message: req.message, conversation: req.conversation });
    return new AgentStream(await this.#stream("AgentService", "InvokeAgent", body, opts), agentEvent);
  }

  /**
   * End a conversation with a managed agent when it is done: the handle stops being valid, a
   * turn still running on it is cancelled and the agent's session is stopped. Resolves to
   * whether the session was stopped now; when it was not, the conversation is ended all the
   * same and the session ends at its idle timeout. Ending a conversation twice is not an error.
   */
  async endConversation(name: string, conversation: string, opts?: CallOptions): Promise<boolean> {
    const d = await this.#unary("AgentService", "EndConversation", { name, conversation }, opts);
    return d.sessionStopped === true;
  }

  async listToolsets(opts?: CallOptions): Promise<Toolset[]> {
    const d = await this.#unary("ToolsetService", "ListToolsets", {}, opts);
    return (d.toolsets ?? []).map((t: Json) => ({ name: t.name ?? "", description: t.description ?? "", mcpPath: t.mcpPath ?? "" }));
  }
}

function needs(d: Json, key: string): Json {
  const v = d[key];
  if (!v || typeof v !== "object") throw new AgentboxError("unknown", `the response has no ${key}`, 200);
  return v as Json;
}
