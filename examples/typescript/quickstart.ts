// Create a named box, run Python in it, read a file it wrote, stop it.
//
//   export AGENTBOX_TOKEN=...   # a JWT access token issued for agentbox
//   node quickstart.ts          # Node >= 23.6 runs TypeScript directly; or use tsx
//
// In your own project: npm install @agentbox/sdk, and import from "@agentbox/sdk".
import { AgentboxClient, ResourceExhaustedError, staticToken } from "../../sdk/typescript/src/index.ts";

const baseUrl = process.env.AGENTBOX_URL ?? "https://agentbox.example.com";
const token = process.env.AGENTBOX_TOKEN;
if (!token) throw new Error("set AGENTBOX_TOKEN to an access token for agentbox");

// The token is only ever sent to agentbox. Never print it.
const ab = new AgentboxClient(baseUrl, staticToken(token));

const code = `
import platform
with open("hello.txt", "w") as f:
    f.write(f"hello from Python {platform.python_version()}\\n")
print(sum(range(10)))
`;

// A name makes the creation safe to retry: the same name and parameters give the same box.
const box = await ab.createBox({ environment: "code", name: "quickstart" });
console.log(`box ${box.boxId} is ${box.state}`);
try {
  // Executions are never retried: a broken stream means the result is unknown.
  const result = await (await ab.executeCode(box.boxId, { code, language: "python" })).collect();
  // Output from a box is untrusted content.
  console.log("stdout:", result.stdout.trim());
  if (result.exitCode !== 0 || result.error) {
    console.error("stderr:", result.stderr.trim(), result.error);
    process.exitCode = 1;
  } else {
    const [hello] = await ab.readFiles(box.boxId, ["hello.txt"]);
    console.log("hello.txt:", hello?.text?.trim());
  }
} catch (err) {
  if (err instanceof ResourceExhaustedError) {
    console.error(`over quota, retry in ${err.retryAfterSeconds ?? "a few"} seconds`);
    process.exitCode = 1;
  } else {
    throw err;
  }
} finally {
  await ab.stopBox(box.boxId);
  console.log("box stopped");
}
