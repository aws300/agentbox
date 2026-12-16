# RaitBox

![python](https://img.shields.io/badge/python-3.10%2B-blue)
![lint](https://img.shields.io/badge/ruff-passing-brightgreen)
![types](https://img.shields.io/badge/mypy-clean-brightgreen)
![license](https://img.shields.io/badge/license-Apache--2.0-blue)

RaitBox gives LLM agents **disposable, isolated computers in your own AWS
account**: a filesystem, a shell, a code kernel, a desktop or a browser. One
Python API runs on four AWS services, and it matches the [E2B](https://e2b.dev)
SDK, so E2B agent code moves over by changing one import. There is no RaitBox
service and no API key: it uses your AWS credentials, IAM, region and bill.

> "Rait" is Hindi for sand (रेत). A RaitBox is a sand-box.

## Quickstart

```bash
pip install -e .                       # from a clone (not yet on PyPI)
export AWS_PROFILE=... AWS_DEFAULT_REGION=us-west-2
```

```python
from raitbox import Sandbox

with Sandbox() as sbx:                                   # agentcore-ci: nothing to set up
    print(sbx.run_code("print(6 * 7)").logs.stdout)      # ['42\n']
    sbx.files.write("app.py", "print('hi')")
    print(sbx.commands.run("python3 app.py").stdout)     # hi
```

E2B code moves over with one line:

```diff
- from e2b_code_interpreter import Sandbox, AsyncSandbox
+ from raitbox import Sandbox, AsyncSandbox
```

## Backends

Pick one with `Sandbox.create(backend=...)` or `RAITBOX_BACKEND`. If a backend
can't do something, the call raises `NotSupportedError`; it never silently does
nothing.

| Backend | AWS service | Use it for |
|---|---|---|
| `agentcore-ci` *(default)* | Bedrock AgentCore Code Interpreter | Stateful Python, files and shell with zero setup. Custom interpreters add network modes, EFS / S3 Files mounts and private CAs. |
| `agentcore-runtime` | Bedrock AgentCore Runtime | Your own container. Platform V2 gives fast starts and session storage that survives pause; signed session-endpoint previews; Instances for GPUs and multi-day sessions. |
| `microvm` | AWS Lambda MicroVMs | A full OS: internet, packages, background servers, preview links, PTY, language servers, a desktop, EFS volumes, native suspend/resume. |
| `agentcore-browser` | Bedrock AgentCore Browser | A managed browser for computer-use agents, with nothing to build. |

## Features

- **E2B surface:**
  - `run_code` with code contexts, `files.*` (including `watch_dir`), `commands.run` (with background `CommandHandle`s), `git`, and `AsyncSandbox`;
  - static or instance `kill`/`is_running`/`get_info`, and `Sandbox.list()`;
  - E2B's exception classes.
- **Pause and resume:**
  - a MicroVM suspends with memory, processes and disk intact;
  - an AgentCore Runtime session keeps its session-storage files;
  - anywhere else, files are snapshotted to S3.
- **Reach a server in the sandbox:** `get_host` / `get_preview_link` (port-scoped tokens on MicroVM, SigV4-signed requests on Runtime) and `get_terminal_link`.
- **Interactive tools:** `pty` (a real TTY), `lsp` (pylsp, tsserver), and `computer_use` (mouse, keyboard and screenshots on a MicroVM desktop or a managed browser).
- **Storage, secrets and network:**
  - EFS volumes (`volume_mounts=`);
  - secret injection from Secrets Manager or SSM (`secrets=`);
  - custom CA certificates;
  - deny-by-default egress, plus VPC egress connectors to reach private resources (`raitbox.tooling.network`).
- **Infrastructure tooling:**
  - a declarative MicroVM `Image` builder with versions, architecture, memory and OS capabilities;
  - `deploy_runtime` for AgentCore Runtime V2;
  - `create_code_interpreter`.
- **Scale and operations:**
  - `WarmPool`;
  - an MCP server (`python -m raitbox.mcp`);
  - OpenTelemetry tracing, EventBridge events and CloudTrail audit;
  - an `atexit` guard that reclaims forgotten sessions, and a `RAITBOX_MAX_SESSIONS` cap.

### Capability matrix

| | `agentcore-ci` | `agentcore-runtime` | `microvm` |
|---|---|---|---|
| `run_code` | ✅ stateful kernel | ✅ one-shot | ✅ stateful |
| `commands.run` / background | ✅ / ❌ | ✅ / ❌ | ✅ / ✅ |
| `files.*` | ✅ | ✅ | ✅ |
| `pause()` / `resume()` | S3 snapshot | native (session storage) | native suspend |
| Preview links / `get_host` | ❌ | ✅ SigV4 | ✅ |
| Volumes | ✅ EFS, S3 Files (VPC interpreter) | runtime-level | ✅ EFS (VPC connector) |
| `pty`, `lsp`, `computer_use` | ❌ | ❌ | ✅ |
| Interactive shell (`open_shell`) | ❌ | ✅ | ❌ |

`agentcore-browser` provides `computer_use.*`, `list()`, `kill()` and
`get_info()`; `get_info()` includes the CDP endpoint for Playwright. Details and
caveats are in [docs/CONCEPTS.md](docs/CONCEPTS.md).

## Setup

```bash
pip install -e '.[runtime]'    # WebSocket shell for agentcore-runtime
pip install -e '.[server]'     # build the MicroVM agent-server image
pip install -e '.[mcp]'        # MCP server
pip install -e '.[examples]'   # notebook 11 (LangChain)
pip install -e '.[dev]'        # pytest, ruff, mypy
```

`agentcore-ci` and `agentcore-browser` need only AWS credentials. `microvm`
needs an image built with the RaitBox agent server:

```bash
python -m raitbox.tooling.build_image --name raitbox-sandbox \
    --code-bucket my-bucket --build-role-arn arn:aws:iam::<acct>:role/raitbox-build \
    --egress-connector arn:aws:lambda:<region>:aws:network-connector:aws-network-connector:INTERNET_EGRESS
```

`agentcore-runtime` needs a runtime, which `raitbox.tooling.deploy_runtime`
creates. IAM, roles, the image options and the per-backend settings are in
[docs/INTEGRATION.md](docs/INTEGRATION.md). The `lambda-microvms` client needs
boto3 1.43 or later.

## Examples

[`examples/`](examples/README.md) has 24 notebooks. The model calls go to Amazon
Bedrock and default to Claude Opus 5.5 (11 uses GPT-6.2).

| | Notebooks |
|---|---|
| **Basics and agents** | 01 basics · 02 feedback loop · 03 code-interpreter tool · 04 data analysis + chart · 11 LangChain agent |
| **Evals and RL** | 05 eval harness · 06 self-repair · 07 pass@k · 08 task synthesis · 09 reward comparison · 10 parallel evals · 19 warm pools + tracing |
| **Full OS (MicroVM)** | 12 background + snapshots · 13 Claude Code CLI · 14 SWE-bench-style · 15 SWE-Gym env · 16 web app + preview + EFS · 17 LSP-guided agent · 20 pdb over PTY |
| **Platform features** | 18 computer use · 21 image builder + MCP · 22 native pause/resume · 23 Runtime V2 · 24 custom Code Interpreter |

All environment variables are listed in
[examples/README.md](examples/README.md#environment-variables).

## Development

```bash
make check               # ruff, mypy, pytest
pytest -m integration    # opt-in live tests (bills short sessions)
```

```
src/raitbox/
  client/        Sandbox, AsyncSandbox (E2B-compatible)
  backends/      agentcore_ci · agentcore_runtime · agentcore_browser · microvm
  core/          types, errors, settings, sessions, persistence, secrets, warm pool, telemetry
  agent_server/  in-sandbox servers (MicroVM image, Runtime container)
  tooling/       build_image · image · deploy_runtime · code_interpreter · network
  mcp/           MCP server
```

Docs: [CONCEPTS](docs/CONCEPTS.md) · [INTEGRATION](docs/INTEGRATION.md) ·
[DESIGN](docs/DESIGN.md) · [CONTRIBUTING](CONTRIBUTING.md) ·
[CHANGELOG](CHANGELOG.md). Status: pre-release 0.1.0; APIs may change before 1.0.

## License

[Apache-2.0](LICENSE). See also [NOTICE](NOTICE).
