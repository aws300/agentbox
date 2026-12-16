import assert from "node:assert/strict";
import { test } from "node:test";
import { inspect } from "node:util";

import {
  AgentboxClient,
  AgentboxError,
  AlreadyExistsError,
  FailedPreconditionError,
  NotFoundError,
  PermissionDeniedError,
  ResourceExhaustedError,
  StreamIncompleteError,
  UnauthenticatedError,
  UnavailableError,
  UnimplementedError,
  cachedToken,
  staticToken,
} from "../src/index.ts";

const TOKEN = "eyJhbGciOiJSUzI1NiJ9.test-token.sig";
const BASE = "https://agentbox.example.com";

const BOX = {
  boxId: "bx_1",
  name: "demo",
  environment: "code",
  state: "BOX_STATE_READY",
  createTime: "2026-12-16T10:00:00Z",
  idleTimeout: "900s",
  capabilities: { executeCode: true, files: true },
};

type Handler = (body: Uint8Array, req: Request) => Response | Promise<Response>;

function frame(msg: unknown, flags = 0): Uint8Array {
  const data = new TextEncoder().encode(JSON.stringify(msg));
  const out = new Uint8Array(5 + data.length);
  out[0] = flags;
  new DataView(out.buffer).setUint32(1, data.length);
  out.set(data, 5);
  return out;
}

/** A streaming response whose frames arrive split across chunk boundaries. */
function streamResponse(...frames: Uint8Array[]): Response {
  const all = new Uint8Array(frames.reduce((n, f) => n + f.length, 0));
  let o = 0;
  for (const f of frames) {
    all.set(f, o);
    o += f.length;
  }
  const body = new ReadableStream<Uint8Array>({
    start(c) {
      for (let i = 0; i < all.length; i += 3) c.enqueue(all.slice(i, i + 3));
      c.close();
    },
  });
  return new Response(body, { status: 200, headers: { "content-type": "application/connect+json" } });
}

function json(status: number, body: unknown, headers: Record<string, string> = {}): Response {
  return new Response(typeof body === "string" ? body : JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json", ...headers },
  });
}

function message(body: Uint8Array, req: Request): Record<string, unknown> {
  if (req.headers.get("content-type") === "application/connect+json") {
    assert.equal(body[0], 0);
    assert.equal(new DataView(body.buffer, body.byteOffset).getUint32(1), body.length - 5);
    return JSON.parse(new TextDecoder().decode(body.subarray(5)));
  }
  assert.equal(req.headers.get("content-type"), "application/json");
  return JSON.parse(new TextDecoder().decode(body));
}

function fake(handlers: Record<string, Handler>) {
  const state = { calls: 0 };
  const fetchImpl = async (input: RequestInfo | URL, init?: RequestInit) => {
    state.calls++;
    const req = new Request(input, init);
    assert.equal(req.method, "POST");
    assert.equal(req.headers.get("connect-protocol-version"), "1");
    if (req.headers.get("authorization") !== `Bearer ${TOKEN}`) return json(401, { code: "unauthenticated" });
    const key = new URL(req.url).pathname.replace("/agentbox.v1.", "");
    const h = handlers[key];
    assert.ok(h, `unexpected path ${key}`);
    return h(new Uint8Array(await req.arrayBuffer()), req);
  };
  const client = new AgentboxClient(BASE, staticToken(TOKEN), { fetch: fetchImpl as typeof fetch, createRetries: 2 });
  return { client, state };
}

test("createBox", async () => {
  const { client } = fake({
    "BoxService/CreateBox": (b, r) => {
      assert.deepEqual(message(b, r), { environment: "code", name: "demo", idleTimeout: "300s" });
      return json(200, { box: BOX });
    },
  });
  const box = await client.createBox({ environment: "code", name: "demo", idleTimeoutSeconds: 300 });
  assert.equal(box.boxId, "bx_1");
  assert.equal(box.state, "READY");
  assert.equal(box.idleTimeoutSeconds, 900);
  assert.equal(box.createTime?.toISOString(), "2026-12-16T10:00:00.000Z");
});

const errorCases: [number, Record<string, string>, unknown, typeof AgentboxError, number | undefined][] = [
  [404, {}, { code: "not_found", message: "box not found" }, NotFoundError, undefined],
  [401, {}, { code: 16, message: "invalid token" }, UnauthenticatedError, undefined],
  [403, {}, "<html>proxy</html>", PermissionDeniedError, undefined],
  [409, {}, { code: "already_exists" }, AlreadyExistsError, undefined],
  [429, { "retry-after": "7" }, { code: "resource_exhausted" }, ResourceExhaustedError, 7],
  [503, { "retry-after": "2" }, "", UnavailableError, 2],
  [501, {}, "", UnimplementedError, undefined],
  [400, {}, { code: "failed_precondition" }, FailedPreconditionError, undefined],
  [422, {}, "", FailedPreconditionError, undefined],
];

for (const [status, headers, body, cls, retryAfter] of errorCases) {
  test(`error ${status} -> ${cls.name}`, async () => {
    const { client } = fake({ "BoxService/GetBox": () => json(status, body, headers) });
    await assert.rejects(client.getBox("bx_1"), (err: unknown) => {
      assert.ok(err instanceof cls);
      assert.ok(err instanceof AgentboxError);
      assert.equal(err.httpStatus, status);
      assert.equal(err.retryAfterSeconds, retryAfter);
      assert.ok(!String(err).includes(TOKEN) && !inspect(err).includes(TOKEN));
      return true;
    });
  });
}

test("a named create is retried on unavailable", async () => {
  let n = 0;
  const { client, state } = fake({
    "BoxService/CreateBox": () => (n++ === 0 ? json(503, { code: "unavailable" }, { "retry-after": "0" }) : json(200, { box: BOX })),
  });
  assert.equal((await client.createBox({ name: "demo" })).boxId, "bx_1");
  assert.equal(state.calls, 2);
});

test("an unnamed create is not retried", async () => {
  const { client, state } = fake({ "BoxService/CreateBox": () => json(503, { code: "unavailable" }) });
  await assert.rejects(client.createBox(), UnavailableError);
  assert.equal(state.calls, 1);
});

test("executeCode collects a stream split across chunks", async () => {
  const { client } = fake({
    "BoxService/ExecuteCode": (b, r) => {
      assert.deepEqual(message(b, r), { boxId: "bx_1", language: "LANGUAGE_PYTHON", code: "print(1)" });
      return streamResponse(
        frame({ event: { stdout: "1\n" } }),
        frame({ event: { stderr: "warn" } }),
        frame({ event: { exit: { exitCode: 3, duration: "0.25s" } } }),
        frame({}, 2),
      );
    },
  });
  const result = await (await client.executeCode("bx_1", { code: "print(1)" })).collect();
  assert.deepEqual(result, { stdout: "1\n", stderr: "warn", exitCode: 3, error: "", durationSeconds: 0.25 });
});

test("an error at the end of a stream is typed", async () => {
  const { client } = fake({
    "BoxService/ExecuteCommand": (b, r) => {
      assert.equal(message(b, r).timeout, "60s");
      return streamResponse(
        frame({ event: { stdout: "partial" } }),
        frame({ error: { code: "resource_exhausted", message: "quota" }, metadata: { "Retry-After": ["4"] } }, 2),
      );
    },
  });
  const events: unknown[] = [];
  const stream = await client.executeCommand("bx_1", { command: "ls", timeoutSeconds: 60 });
  await assert.rejects(
    (async () => {
      for await (const e of stream) events.push(e);
    })(),
    (err: any) => err instanceof ResourceExhaustedError && err.retryAfterSeconds === 4,
  );
  assert.deepEqual(events, [{ type: "stdout", text: "partial" }]);
});

test("a broken stream is not retried", async () => {
  const { client, state } = fake({ "BoxService/ExecuteCode": () => streamResponse(frame({ event: { stdout: "x" } })) });
  await assert.rejects((await client.executeCode("bx_1", { code: "x" })).collect(), StreamIncompleteError);
  assert.equal(state.calls, 1);
});

test("files", async () => {
  const { client } = fake({
    "BoxService/WriteFiles": (b, r) => {
      assert.deepEqual(message(b, r).files, [
        { path: "a.txt", text: "hi" },
        { path: "b.bin", data: "AAEC" },
      ]);
      return json(200, {});
    },
    "BoxService/ReadFiles": () => json(200, { files: [{ path: "a.txt", text: "hi" }, { path: "b.bin", data: "AAEC" }] }),
    "BoxService/ListFiles": () => json(200, { files: [{ path: "a.txt", size: "2" }] }),
    "BoxService/RemoveFiles": () => json(200, {}),
  });
  await client.writeFiles("bx_1", [{ path: "a.txt", text: "hi" }, { path: "b.bin", data: new Uint8Array([0, 1, 2]) }]);
  const files = await client.readFiles("bx_1", ["a.txt", "b.bin"]);
  assert.equal(files[0]?.text, "hi");
  assert.deepEqual(files[1]?.data, new Uint8Array([0, 1, 2]));
  assert.equal((await client.listFiles("bx_1"))[0]?.size, 2);
  await client.removeFiles("bx_1", ["a.txt"]);
});

test("connectBrowser, tickets and redaction", async () => {
  const { client } = fake({
    "BrowserService/ConnectBrowser": () => json(200, { cdpUrl: "wss://agentbox.example.com/v1/browsers/br_1/cdp" }),
    "BrowserService/CreateBrowserTicket": () => json(200, { cdpUrl: "wss://agentbox.example.com/v1/browsers/br_1/cdp?ticket=SECRET" }),
    "BrowserService/RequestLiveView": () => json(200, { viewPageUrl: "https://agentbox.example.com/view/r1" }),
  });
  const conn = await client.connectBrowser("br_1");
  assert.deepEqual(conn.headers(), { Authorization: `Bearer ${TOKEN}` });
  const ticket = await client.createBrowserTicket("br_1");
  assert.ok(ticket.url.includes("ticket="));
  for (const s of [inspect(conn), JSON.stringify(conn), inspect(ticket), JSON.stringify(ticket), String(ticket)]) {
    assert.ok(!s.includes(TOKEN) && !s.includes("SECRET"), s);
  }
  assert.ok((await client.requestLiveView("br_1")).viewPageUrl.endsWith("/view/r1"));
});

test("invokeAgent", async () => {
  const { client } = fake({
    "AgentService/InvokeAgent": (b, r) => {
      assert.deepEqual(message(b, r), { name: "researcher", message: "hi" });
      return streamResponse(
        frame({ conversation: "cv_1" }),
        frame({ text: "hel" }),
        frame({ text: "lo" }),
        frame({ done: { stopReason: "end_turn" } }),
        frame({}, 2),
      );
    },
  });
  const reply = await (await client.invokeAgent("researcher", { message: "hi" })).collect();
  assert.deepEqual(reply, { conversation: "cv_1", text: "hello", stopReason: "end_turn", error: "" });
});

test("search and lists", async () => {
  const { client } = fake({
    "SearchService/Search": (b, r) => {
      assert.deepEqual(message(b, r), { query: "agentcore", maxResults: 3, publishedAfter: "2026-01-01T00:00:00.000Z" });
      return json(200, { results: [{ title: "t", url: "https://example.com" }] });
    },
    "ToolsetService/ListToolsets": () => json(200, { toolsets: [{ name: "public", mcpPath: "/mcp/toolsets/public" }] }),
    "AgentService/ListAgents": () => json(200, {}),
    "AgentService/EndConversation": (b, r) => {
      assert.deepEqual(message(b, r), { name: "helper", conversation: "c0ffee" });
      return json(200, { sessionStopped: true });
    },
    "BrowserService/ListBrowsers": () => json(200, { browsers: [{ browserId: "br_1", state: 2, control: "BROWSER_CONTROL_AGENT" }] }),
  });
  const results = await client.search({ query: "agentcore", maxResults: 3, publishedAfter: new Date("2026-01-01T00:00:00Z") });
  assert.equal(results[0]?.url, "https://example.com");
  assert.equal((await client.listToolsets())[0]?.mcpPath, "/mcp/toolsets/public");
  assert.deepEqual(await client.listAgents(), []);
  assert.equal(await client.endConversation("helper", "c0ffee"), true);
  const [b] = await client.listBrowsers();
  assert.deepEqual([b?.state, b?.control], ["READY", "AGENT"]);
});

test("token providers", async () => {
  let fetches = 0;
  const provider = cachedToken(async () => {
    fetches++;
    return { token: TOKEN, expiresAt: Date.now() + 300_000 };
  });
  assert.deepEqual(await Promise.all([provider(), provider(), provider()]), [TOKEN, TOKEN, TOKEN]);
  assert.equal(await provider(), TOKEN);
  assert.equal(fetches, 1);

  let calls = 0;
  const client = new AgentboxClient(BASE, () => "two words", {
    fetch: (async () => {
      calls++;
      return json(200, {});
    }) as typeof fetch,
  });
  await assert.rejects(client.listBoxes(), /malformed token/);
  assert.equal(calls, 0);
});

test("base URL", () => {
  for (const u of ["https://agentbox.example.com", "http://localhost:8080", "http://127.0.0.1:1/"]) {
    new AgentboxClient(u, staticToken(TOKEN));
  }
  for (const u of ["http://agentbox.example.com", "agentbox.example.com", "https://agentbox.example.com/?x=1"]) {
    assert.throws(() => new AgentboxClient(u, staticToken(TOKEN)), TypeError);
  }
  new AgentboxClient("http://agentbox.internal", staticToken(TOKEN), { allowInsecureHttp: true });
});
