/**
 * The two bidirectional calls of a box: the interactive shell and a command with standard input.
 *
 * They run as Connect over WebSocket: one WebSocket per call on the procedure's path, with the
 * subprotocol "connectrpc.1+json" and text messages that start with one letter. "M" carries the
 * request headers (the access token goes there, never on the handshake or in the URL), "B" one
 * JSON message, "C" the end of the client's messages and "S" the end of the call, with its error.
 * A browser can open them: nothing but the standard WebSocket is needed.
 */
import { AgentboxError, FailedPreconditionError, StreamIncompleteError, errorFromEndStream } from "./errors.ts";
import { type ExecEvent, type ExecResult, type Json, execEvent, fromBase64, toBase64 } from "./types.ts";

const SUBPROTOCOL = "connectrpc.1+json";
/** How many bytes of input one message carries. The server takes 1 MiB. */
const CHUNK = 256 << 10;

const encoder = new TextEncoder();

/** The part of the standard WebSocket the SDK uses; pass another implementation in ClientOptions. */
export type WebSocketConstructor = new (url: string, protocols?: string | string[]) => WebSocket;

/** Whether err is the refusal of executeCommandStream by an environment that cannot feed a
 * running command. Use executeCommand there. */
export function isStdinNotSupported(err: unknown): boolean {
  // The message of an AgentboxError is "<code>: <server message>".
  return err instanceof FailedPreconditionError && err.message.startsWith("failed_precondition: stdin_not_supported");
}

type Item = { msg: Json } | { end: unknown };

/** One call over its own WebSocket. */
export class WsCall {
  readonly #ws: WebSocket;
  readonly #items: Item[] = [];
  #wake: (() => void) | undefined;
  #ended = false;

  private constructor(ws: WebSocket) {
    this.#ws = ws;
    ws.addEventListener("message", (ev: MessageEvent) => this.#receive(ev.data));
    // A connection that ends without "S" is an unknown result, not a clean end.
    ws.addEventListener("close", () => this.#push({ end: new StreamIncompleteError() }));
    ws.addEventListener("error", () => this.#push({ end: new StreamIncompleteError() }));
  }

  /** Open the call and send its headers and first message. */
  static open(ctor: WebSocketConstructor, baseUrl: string, method: string, auth: string, first: Json, signal?: AbortSignal): Promise<WsCall> {
    const url = `${baseUrl.replace(/^http/, "ws")}/agentbox.v1.BoxService/${method}`;
    return new Promise((resolve, reject) => {
      if (signal?.aborted) return reject(signal.reason);
      const ws = new ctor(url, SUBPROTOCOL);
      const abort = () => {
        ws.close();
        reject(signal?.reason);
      };
      // The standard WebSocket does not tell why a handshake failed.
      const failed = () => reject(new AgentboxError("unavailable", "the WebSocket could not be opened or was refused"));
      signal?.addEventListener("abort", abort, { once: true });
      ws.addEventListener("error", failed, { once: true });
      ws.addEventListener("close", failed, { once: true });
      ws.addEventListener(
        "open",
        () => {
          ws.removeEventListener("error", failed);
          ws.removeEventListener("close", failed);
          signal?.removeEventListener("abort", abort);
          const call = new WsCall(ws);
          // For the rest of the call the signal ends it.
          signal?.addEventListener("abort", () => call.#abort(signal.reason), { once: true });
          ws.send(`M${JSON.stringify([["authorization", auth]])}`);
          call.send(first);
          resolve(call);
        },
        { once: true },
      );
    });
  }

  #abort(reason: unknown): void {
    this.#push({ end: reason ?? new AgentboxError("canceled", "the call was aborted") });
    this.#ws.close();
  }

  #push(item: Item): void {
    if (this.#ended) return;
    if ("end" in item) this.#ended = true;
    this.#items.push(item);
    this.#wake?.();
  }

  #receive(data: unknown): void {
    if (typeof data !== "string" || data === "") {
      return this.#push({ end: new AgentboxError("unknown", "the server sent an unknown Connect message") });
    }
    const body = data.slice(1);
    try {
      if (data[0] === "B") {
        this.#push({ msg: body ? (JSON.parse(body) as Json) : {} });
      } else if (data[0] === "S") {
        const end: Json = body ? JSON.parse(body) : {};
        const err = end.error && typeof end.error === "object" ? errorFromEndStream(end.error, end.metadata) : undefined;
        this.#push({ end: err });
        this.#ws.close();
      } else if (data[0] !== "M") {
        this.#push({ end: new AgentboxError("unknown", "the server sent an unknown Connect message") });
      }
    } catch {
      this.#push({ end: new AgentboxError("unknown", "the server sent a message that is not JSON") });
    }
  }

  send(msg: Json): void {
    if (this.#ws.readyState !== 1) throw new StreamIncompleteError("the stream is closed");
    this.#ws.send(`B${JSON.stringify(msg)}`);
  }

  /** The next message; undefined at the clean end of the call; throws the error it ended with. */
  async next(): Promise<Json | undefined> {
    for (;;) {
      const item = this.#items[0];
      if (!item) {
        await new Promise<void>((resolve) => (this.#wake = resolve));
        this.#wake = undefined;
        continue;
      }
      if ("msg" in item) {
        this.#items.shift();
        return item.msg;
      }
      if (item.end !== undefined) throw item.end;
      return undefined;
    }
  }

  /** End the call. With halfClose the server is told first that the client is done. */
  close(halfClose = false): void {
    if (halfClose && !this.#ended && this.#ws.readyState === 1) this.#ws.send("C");
    this.#push({ end: undefined });
    this.#ws.close();
  }
}

function bytes(data: Uint8Array | string): Uint8Array {
  return typeof data === "string" ? encoder.encode(data) : data;
}

function sendChunks(call: WsCall, key: string, data: Uint8Array | string): void {
  const raw = bytes(data);
  for (let i = 0; i < raw.length; i += CHUNK) call.send({ [key]: toBase64(raw.subarray(i, i + CHUNK)) });
}

/**
 * The interactive shell of a box: a login shell on a terminal. Iterate it with `for await` for
 * what the terminal prints (bytes: decode them with a streaming TextDecoder); `write` types into
 * it. The output ends when the shell exited (`exited` is then true). agentbox ends a session
 * whose output is not read (code "aborted", the message starts with "slow_reader") and one that
 * is an hour old ("deadline_exceeded", "max_stream_age"). `close()` ends the shell. Output is
 * untrusted content.
 */
export class Shell implements AsyncIterable<Uint8Array> {
  readonly #call: WsCall;
  #exited = false;

  constructor(call: WsCall) {
    this.#call = call;
  }

  /** Whether the shell exited by itself. Meaningful once the output ended. */
  get exited(): boolean {
    return this.#exited;
  }

  /** The next piece of output, or undefined when the shell ended. */
  async read(): Promise<Uint8Array | undefined> {
    for (;;) {
      const msg = await this.#call.next();
      if (!msg) return undefined;
      if (msg.exit !== undefined) this.#exited = true;
      if (typeof msg.data === "string" && msg.data) return fromBase64(msg.data);
    }
  }

  async *[Symbol.asyncIterator](): AsyncIterator<Uint8Array> {
    for (let data = await this.read(); data; data = await this.read()) yield data;
  }

  /** Type into the terminal. */
  write(data: Uint8Array | string): void {
    sendChunks(this.#call, "data", data);
  }

  resize(cols: number, rows: number): void {
    this.#call.send({ resize: { cols, rows } });
  }

  close(): void {
    this.#call.close(true);
  }
}

/**
 * A running command that takes standard input. Iterate it for its events, or call `collect()`;
 * `write` feeds its input. A command that reads its input to the end only exits after
 * `closeStdin()`. Never retried.
 */
export class CommandStream implements AsyncIterable<ExecEvent> {
  readonly #call: WsCall;

  constructor(call: WsCall) {
    this.#call = call;
  }

  async *[Symbol.asyncIterator](): AsyncIterator<ExecEvent> {
    for (let msg = await this.#call.next(); msg; msg = await this.#call.next()) yield execEvent(msg);
  }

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

  write(data: Uint8Array | string): void {
    sendChunks(this.#call, "stdin", data);
  }

  /** End the command's standard input. The events keep coming until the command exits. */
  closeStdin(): void {
    this.#call.send({ closeStdin: true });
  }

  signal(signal: "term" | "kill"): void {
    this.#call.send({ signal: signal === "kill" ? "EXEC_SIGNAL_KILL" : "EXEC_SIGNAL_TERM" });
  }

  /** Stop reading and end the call. */
  cancel(): void {
    this.#call.close();
  }
}
