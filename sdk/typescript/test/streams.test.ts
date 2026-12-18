import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { type IncomingMessage, createServer } from "node:http";
import type { AddressInfo } from "node:net";
import type { Duplex } from "node:stream";
import { test } from "node:test";

import {
  AgentboxClient,
  AgentboxError,
  FailedPreconditionError,
  StreamIncompleteError,
  UnauthenticatedError,
  isStdinNotSupported,
  staticToken,
} from "../src/index.ts";

const TOKEN = "eyJhbGciOiJSUzI1NiJ9.test-token.sig";
const b64 = (s: string) => Buffer.from(s).toString("base64");

/** The server side of one WebSocket: enough of RFC 6455 to exchange text messages. */
class Peer {
  readonly socket: Duplex;
  #buf = Buffer.alloc(0);
  #messages: string[] = [];
  #wake: (() => void) | undefined;
  #closed = false;

  constructor(socket: Duplex) {
    this.socket = socket;
    socket.on("data", (chunk: Buffer) => {
      this.#buf = Buffer.concat([this.#buf, chunk]);
      this.#parse();
      this.#wake?.();
    });
    socket.on("close", () => {
      this.#closed = true;
      this.#wake?.();
    });
    socket.on("error", () => {});
  }

  #parse(): void {
    for (;;) {
      if (this.#buf.length < 2) return;
      let size = this.#buf[1]! & 0x7f;
      let at = 2;
      if (size === 126) {
        if (this.#buf.length < 4) return;
        size = this.#buf.readUInt16BE(2);
        at = 4;
      } else if (size === 127) {
        if (this.#buf.length < 10) return;
        size = Number(this.#buf.readBigUInt64BE(2));
        at = 10;
      }
      assert.ok(this.#buf[1]! & 0x80, "the client must mask its frames");
      if (this.#buf.length < at + 4 + size) return;
      const mask = this.#buf.subarray(at, at + 4);
      const payload = Buffer.from(this.#buf.subarray(at + 4, at + 4 + size));
      for (let i = 0; i < payload.length; i++) payload[i]! ^= mask[i % 4]!;
      const op = this.#buf[0]! & 0x0f;
      this.#buf = this.#buf.subarray(at + 4 + size);
      if (op === 0x1) this.#messages.push(payload.toString());
      if (op === 0x8) this.socket.end();
    }
  }

  /** The next text message of the client, or "" when the connection ended. */
  async read(): Promise<string> {
    while (this.#messages.length === 0) {
      if (this.#closed) return "";
      await new Promise<void>((resolve) => (this.#wake = resolve));
    }
    return this.#messages.shift()!;
  }

  send(text: string): void {
    const data = Buffer.from(text);
    const head = data.length < 126 ? Buffer.from([0x81, data.length]) : Buffer.from([0x81, 126, data.length >> 8, data.length & 0xff]);
    this.socket.write(Buffer.concat([head, data]));
  }
}

/** Serve one procedure the way agentbox does; `seen` collects what the client sent. */
async function fake(method: string, handler: (p: Peer, seen: string[]) => Promise<void>, status = 101) {
  const seen: string[] = [];
  const server = createServer();
  server.on("upgrade", (req: IncomingMessage, socket: Duplex) => {
    if (status !== 101) return void socket.end(`HTTP/1.1 ${status} Refused\r\nContent-Length: 0\r\n\r\n`);
    assert.equal(req.url, `/agentbox.v1.BoxService/${method}`);
    assert.equal(req.headers["sec-websocket-protocol"], "connectrpc.1+json");
    // The token travels in the first message, never on the handshake.
    assert.equal(req.headers.authorization, undefined);
    const accept = createHash("sha1").update(`${req.headers["sec-websocket-key"]}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`).digest("base64");
    socket.write(
      "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
        `Sec-WebSocket-Protocol: connectrpc.1+json\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`,
    );
    const peer = new Peer(socket);
    void (async () => {
      assert.equal(await peer.read(), `M[["authorization","Bearer ${TOKEN}"]]`);
      await handler(peer, seen);
    })();
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  return {
    seen,
    client: new AgentboxClient(base, staticToken(TOKEN)),
    close: () => {
      server.closeAllConnections();
      server.close();
    },
  };
}

test("shell", async () => {
  const f = await fake("Shell", async (p, seen) => {
    seen.push(await p.read()); // start
    p.send("M[]");
    p.send(`B{"data":"${b64("$ ")}"}`);
    seen.push(await p.read()); // data
    seen.push(await p.read()); // resize
    p.send(`B{"data":"${b64("hi\r\n")}"}`);
    p.send('B{"exit":{}}');
    p.send("S{}");
  });
  try {
    const sh = await f.client.shell("bx_1", { cols: 120, rows: 40 });
    assert.equal(Buffer.from((await sh.read())!).toString(), "$ ");
    sh.write("echo hi\n");
    sh.resize(80, 24);
    let out = "";
    for await (const data of sh) out += Buffer.from(data).toString();
    assert.equal(out, "hi\r\n");
    assert.equal(sh.exited, true);
    assert.equal(await sh.read(), undefined);
    sh.close();
    assert.deepEqual(f.seen, [
      'B{"start":{"boxId":"bx_1","size":{"cols":120,"rows":40}}}',
      `B{"data":"${b64("echo hi\n")}"}`,
      'B{"resize":{"cols":80,"rows":24}}',
    ]);
  } finally {
    f.close();
  }
});

test("executeCommandStream", async () => {
  const f = await fake("ExecuteCommandStream", async (p, seen) => {
    seen.push(await p.read());
    p.send("M[]");
    for (;;) {
      const text = await p.read();
      seen.push(text);
      const msg = JSON.parse(text.slice(1));
      if (msg.closeStdin || msg.signal) break;
      p.send(`B${JSON.stringify({ event: { stdout: Buffer.from(msg.stdin, "base64").toString().toUpperCase() } })}`);
    }
    p.send('B{"event":{"exit":{"exitCode":3,"duration":"0.5s"}}}');
    p.send("S{}");
  });
  try {
    const cmd = await f.client.executeCommandStream("bx_1", { command: "tr a-z A-Z", timeoutSeconds: 60 });
    cmd.write("one\n");
    cmd.closeStdin();
    const result = await cmd.collect();
    assert.deepEqual([result.stdout, result.exitCode, result.durationSeconds], ["ONE\n", 3, 0.5]);
    assert.deepEqual(f.seen, [
      'B{"start":{"boxId":"bx_1","command":"tr a-z A-Z","timeout":"60s"}}',
      `B{"stdin":"${b64("one\n")}"}`,
      'B{"closeStdin":true}',
    ]);

    const killed = await f.client.executeCommandStream("bx_1", { command: "sleep 300" });
    killed.signal("term");
    assert.equal((await killed.collect()).exitCode, 3);
    assert.equal(f.seen.at(-1), 'B{"signal":"EXEC_SIGNAL_TERM"}');
  } finally {
    f.close();
  }
});

test("stream errors", async () => {
  const refuse = await fake("ExecuteCommandStream", async (p) => {
    await p.read();
    p.send(
      'S{"error":{"code":"failed_precondition","message":"stdin_not_supported: environment \\"code\\" cannot feed a running command; use ExecuteCommand"}}',
    );
  });
  const slow = await fake("Shell", async (p) => {
    await p.read();
    p.send('S{"error":{"code":"aborted","message":"slow_reader: the stream was ended"}}');
  });
  const broken = await fake("Shell", async (p) => {
    await p.read();
    p.socket.destroy();
  });
  const silent = await fake("Shell", async (p) => {
    while ((await p.read()) !== "") {}
  });
  const refused = await fake("Shell", async () => {}, 403);
  try {
    const cmd = await refuse.client.executeCommandStream("bx_1", { command: "cat" });
    const err = await cmd.collect().catch((e: unknown) => e);
    assert.ok(err instanceof FailedPreconditionError && isStdinNotSupported(err));
    assert.equal(isStdinNotSupported(new FailedPreconditionError("failed_precondition", "no shell")), false);

    const sh = await slow.client.shell("bx_1");
    await assert.rejects(sh.read(), (e: unknown) => e instanceof AgentboxError && e.code === "aborted" && /slow_reader/.test(e.message));

    // A connection that ends without the end of the call is an unknown result.
    await assert.rejects((await broken.client.shell("bx_1")).read(), StreamIncompleteError);

    // The signal ends a session; a refused handshake is the error of the call.
    const abort = new AbortController();
    const quiet = await silent.client.shell("bx_1", {}, { signal: abort.signal });
    setTimeout(() => abort.abort(), 20);
    await assert.rejects(quiet.read(), (e: unknown) => (e as Error).name === "AbortError");
    await assert.rejects(refused.client.shell("bx_1"), (e: unknown) => e instanceof AgentboxError && !e.message.includes("127.0.0.1"));
  } finally {
    for (const f of [refuse, slow, broken, silent, refused]) f.close();
  }
});

// Against a real agentbox and a ready box with a shell and stdin. The backend's end-to-end test
// runs it against the server it starts (AGENTBOX_SDK_E2E).
const live = [process.env.AGENTBOX_URL, process.env.AGENTBOX_TOKEN, process.env.AGENTBOX_BOX_ID];
test("live streams", { skip: live.every(Boolean) ? false : "AGENTBOX_URL, AGENTBOX_TOKEN and AGENTBOX_BOX_ID are not set" }, async () => {
  const [base, token, boxId] = live as [string, string, string];
  const ab = new AgentboxClient(base, staticToken(token));

  const sh = await ab.shell(boxId, { cols: 132, rows: 43 });
  sh.write("echo sdk-$((6*7)) size=$(stty size); exit\n");
  let out = "";
  for await (const data of sh) out += Buffer.from(data).toString();
  assert.match(out, /sdk-42/);
  assert.match(out, /size=43 132/);
  assert.equal(sh.exited, true);

  const cmd = await ab.executeCommandStream(boxId, { command: "tr a-z A-Z; exit 5" });
  cmd.write("from the typescript sdk\n");
  cmd.closeStdin();
  const result = await cmd.collect();
  assert.deepEqual([result.stdout, result.exitCode], ["FROM THE TYPESCRIPT SDK\n", 5]);

  const killed = await ab.executeCommandStream(boxId, { command: "exec sleep 300" });
  killed.signal("term");
  assert.notEqual((await killed.collect()).exitCode, 0);

  const bad = await new AgentboxClient(base, staticToken("not-a-token")).shell(boxId);
  await assert.rejects(bad.read(), UnauthenticatedError);
});
