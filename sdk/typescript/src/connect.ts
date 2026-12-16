/**
 * Connect streaming framing. Every message is a 5-byte prefix (a flag byte, a big-endian uint32
 * length) and the JSON message. The last frame has flag 0x02 and holds
 * {"error": {...}, "metadata": {...}} instead of a message.
 */
import { AgentboxError, StreamIncompleteError, errorFromEndStream } from "./errors.ts";
import type { Json } from "./types.ts";

const FLAG_COMPRESSED = 0x01;
const FLAG_END_STREAM = 0x02;
const MAX_FRAME = 16 << 20;

const encoder = new TextEncoder();
const decoder = new TextDecoder();

export function envelope(message: Json): Uint8Array<ArrayBuffer> {
  const data = encoder.encode(JSON.stringify(message));
  const out = new Uint8Array(5 + data.length);
  new DataView(out.buffer).setUint32(1, data.length);
  out.set(data, 5);
  return out;
}

/** Yields the messages of a Connect streaming response body; throws the end-of-stream error. */
export async function* frames(body: ReadableStream<Uint8Array>): AsyncGenerator<Json> {
  const reader = body.getReader();
  let buf = new Uint8Array(0);
  try {
    for (;;) {
      let chunk: ReadableStreamReadResult<Uint8Array>;
      try {
        chunk = await reader.read();
      } catch (err) {
        throw new StreamIncompleteError(`the stream broke (${(err as Error)?.name ?? "error"}); the result is unknown`);
      }
      if (chunk.done) throw new StreamIncompleteError();
      const next = new Uint8Array(buf.length + chunk.value.length);
      next.set(buf);
      next.set(chunk.value, buf.length);
      buf = next;

      while (buf.length >= 5) {
        const flags = buf[0] ?? 0;
        const size = new DataView(buf.buffer, buf.byteOffset, 5).getUint32(1);
        if (size > MAX_FRAME) throw new AgentboxError("unknown", `stream message of ${size} bytes exceeds the limit`);
        if (buf.length < 5 + size) break;
        const data = buf.subarray(5, 5 + size);
        buf = buf.slice(5 + size);
        if (flags & FLAG_COMPRESSED) {
          throw new AgentboxError("unknown", "the server sent a compressed message, which was not requested");
        }
        const msg: Json = data.length ? JSON.parse(decoder.decode(data)) : {};
        if (flags & FLAG_END_STREAM) {
          if (msg.error && typeof msg.error === "object") throw errorFromEndStream(msg.error, msg.metadata);
          return;
        }
        yield msg;
      }
    }
  } finally {
    reader.cancel().catch(() => {});
  }
}
