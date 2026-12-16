# e2b-agentcore

E2B-compatible sandbox SDK backed by **Amazon Bedrock AgentCore Code Interpreter**.

Write code against the familiar [E2B](https://e2b.dev) API; sandboxes run as
AgentCore Code Interpreter sessions in **your own AWS account** (Firecracker
microVM isolation, SigV4 auth, AWS billing).

```python
# from e2b_code_interpreter import Sandbox    # before
from e2b_agentcore import Sandbox             # after

with Sandbox() as sbx:
    execution = sbx.run_code("print('hello world')")
    print(execution.logs.stdout)          # ['hello world\n']

    sbx.files.write("app/main.py", "print(6*7)")
    print(sbx.commands.run("python3 app/main.py").stdout)
```

## Install

```bash
pip install -e .
# dev: pip install -e '.[dev]'
```

## Auth & region

Uses the standard AWS credential chain — no E2B API key. The `api_key`
parameter is accepted for signature compatibility and ignored.

```bash
export AWS_PROFILE=e2b-dev            # least-privilege profile recommended
export AWS_DEFAULT_REGION=us-west-2   # a region where AgentCore is available
```

Minimal IAM actions: `bedrock-agentcore:StartCodeInterpreterSession`,
`InvokeCodeInterpreter`, `StopCodeInterpreterSession`. Add S3 read/write on
your snapshot bucket for `pause()/resume()`, and
`bedrock-agentcore-control:CreateCodeInterpreter` if you build custom templates.

## Compatibility matrix

| E2B surface | Status | Notes |
|---|---|---|
| `Sandbox()` / `Sandbox.create()` / `kill()` / context manager | ✅ | |
| `timeout=` | ✅ | Maps to session idle timeout. **Hard cap: 8 h per session** |
| `template=` | ✅ | Maps to a Code Interpreter identifier (default `aws.codeinterpreter.v1`; pass a custom interpreter ID). Arbitrary Dockerfile templates are NOT supported |
| `envs=` | ✅ | Exported into the kernel at start |
| `run_code()` → `Execution(.text/.logs/.error)` | ✅ | Stateful IPython kernel; python / javascript / typescript |
| `files.write/read/list/remove/exists` | ✅ | Text + binary; `read(format="bytes")` returns `bytearray` |
| `commands.run()` → `CommandResult` | ✅⚠️ | See pty quirk below. Raises `CommandExitException` on non-zero exit |
| `AsyncSandbox` | ✅ | Thread-offloading wrapper, `async with` preserved |
| `pause()` / `resume()` | 🟡 pseudo | S3 file snapshot; **files survive, kernel memory does not**. Needs `E2B_AGENTCORE_SNAPSHOT_BUCKET` or `bucket=` |
| `get_host(port)` | ❌ | No network path into AgentCore sandboxes → raises `NotSupportedError`. Retrieve artifacts via `files.read()` |
| Rich results (png/html), `on_stdout` streaming callbacks | ❌ | AgentCore returns plain text content only |

## Known quirks (verified live)

1. **Command output is pty-merged**: the sandbox merges stdout+stderr of shell
   commands into one stream (CRLF line endings) which the API reports in its
   `stderr` field. This SDK exposes the merged stream as `CommandResult.stdout`.
2. **stdout trailing newline**: AgentCore strips it; the SDK restores it to
   match E2B/Jupyter `print()` semantics.
3. **Stateful kernel**: `run_code` calls share one IPython kernel per sandbox
   (variables persist). Expression values are appended to stdout as well.
4. **No internet in the default sandbox**: `aws.codeinterpreter.v1` runs in
   SANDBOX network mode — `pip install` from PyPI FAILS. Common scientific
   libraries (numpy, pandas, ...) are preinstalled. For internet access,
   create a custom interpreter with `networkMode=PUBLIC`
   (`bedrock-agentcore-control:create_code_interpreter`) and pass its ID as
   `template=`.

Full verified API reference: [docs/api-shapes.md](docs/api-shapes.md).

## Cost guardrails

Sessions bill per runtime second until stopped (or idle timeout, default here
300 s; service default 15 min). Protections built in:

- atexit hook stops any sandbox you forgot to `kill()` (with a `ResourceWarning`)
- `E2B_AGENTCORE_MAX_SESSIONS=N` caps concurrent sessions
- Always prefer `with Sandbox() as sbx:` so cleanup is automatic

After experiments, delete any custom interpreters you created
(`bedrock-agentcore-control: delete_code_interpreter`).

## Examples

Standalone runnable scripts in [examples/](examples/) — all live-verified
except 06 (needs an S3 bucket):

| Script | Shows |
|---|---|
| `01_hello_sandbox.py` | Basic run_code, stateful kernel, error objects |
| `02_files.py` | Text/binary file round-trip, list/remove/exists |
| `03_commands.py` | Shell commands, failure handling, the no-internet limitation |
| `04_ai_agent_tool.py` | The AI-agent pattern: execute LLM code + error feedback loop |
| `05_async_concurrent.py` | 3 isolated sandboxes running concurrently |
| `06_pause_resume.py` | S3 snapshot pause/resume (requires bucket + S3 IAM perms) |

```bash
export AWS_PROFILE=e2b-dev AWS_DEFAULT_REGION=us-west-2
python3 examples/01_hello_sandbox.py
```

## Tests

```bash
pytest                                  # unit tests (no AWS access needed)
AWS_PROFILE=... AWS_DEFAULT_REGION=us-west-2 \
  pytest -m integration -v              # live tests (bills short sessions)
python3 scripts/validate_api.py         # raw API shape validation
```
