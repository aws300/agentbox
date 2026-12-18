# agentbox base image

A container image for custom agentbox environments on **Amazon Bedrock AgentCore Runtime v2**
(microVM sessions; never Runtime Instances). It is a Debian 13 userland with common tools and
`boxd`, a small static Go daemon. Verified on AgentCore on 2026-12-16 (us-west-2); what was
measured is at the end of this page.

| Port | What it serves | Who calls it |
| --- | --- | --- |
| 8080 | The Runtime HTTP container contract: `GET /ping`, `POST /invocations`, and `POST /warmup` for the optional build warmup hook | AgentCore |
| 8000 | The box protocol: processes, files, the interactive shell, `GET /health`, `POST /init` | agentbox, through the runtime's session endpoint |

- `/ping` answers `HealthyBusy` while a process or a shell is running, so AgentCore does not
  reap the session as idle in the middle of a long command, and `Healthy` otherwise.
- `/invocations` is the box initialisation. agentbox calls it when it creates a box and again
  on every retry, so it is repeatable: it makes sure the workspace exists and remembers the
  session the caller names (`{"action":"init","session":"<id>"}`).
- A request of the box protocol may name its session in the header `X-Boxd-Session`. boxd
  answers 410 with `X-Boxd-Error: session-mismatch` unless it was initialised with that session.
  AgentCore starts a new, empty session under the address of one that has ended; this is how
  agentbox finds out that a box is gone instead of continuing in an empty one.
- `/warmup` is for images whose programs are large. A session starts from a snapshot of the
  runtime, and files of the snapshot are slow the first time they are read. Set
  `BOXD_WARMUP_COMMAND` in your image to a command that does what a session does first, and create
  the runtime with `hooksConfiguration.build.warmup.action.httpPost.path = "/warmup"`: boxd runs
  the command once while the runtime is prepared, which makes the files it reads fast for new
  sessions ([lifecycle hooks](../../reference/sources/aws-agentcore-devguide/runtime-lifecycle-hooks.md)).
  The command has 100 seconds; a failure is logged and does not fail the runtime.
- The box protocol is a subset of the interface of E2B's envd: the `process.Process` and
  `filesystem.Filesystem` Connect services and `/files`. On top of it `GET /shell` is a
  terminal over WebSocket.
- boxd authenticates nothing. The box protocol is reachable only through the session endpoint,
  where AgentCore requires SigV4 or a JWT on every request
  ([session endpoints](../../reference/sources/aws-agentcore-devguide/runtime-session-endpoints.md)).
  Do not publish port 8000 any other way.
- Everything runs as the non-root user `box` (uid 1000). The file interfaces are confined to
  `/workspace`: a path outside it, or one that leaves it through a symbolic link, is refused.
  An image may add directories in which a regular file can be read and removed, and nothing
  more ("Extra file roots" below); this image adds none.
  Commands are not confined; they see the whole container, which is the box.

## The box protocol

| Operation | Request |
| --- | --- |
| Run a process, streaming output and the exit code | `POST /process.Process/Start` (server stream). `process.cwd` is the working directory; the Connect timeout (`Connect-Timeout-Ms`) ends the process and its children |
| Run on a terminal | The same with `pty.size`; input with `SendInput`, resize with `Update` |
| List, signal, write stdin, close stdin | `List`, `SendSignal`, `SendInput`, `CloseStdin` |
| Stat, list, make a directory, move, remove | `POST /filesystem.Filesystem/{Stat,ListDir,MakeDir,Move,Remove}` |
| Read a file | `GET /files?path=…` (binary safe) |
| Write a file | `POST /files?path=…` with `application/octet-stream`, or `multipart/form-data` with `file` parts |
| Interactive shell | `GET /shell?cols=…&rows=…` (WebSocket). Binary frames are terminal bytes; a text frame `{"type":"resize","cols":120,"rows":40}` resizes |
| Health | `GET /health` → 204 |
| Set environment variables | `POST /init` with `{"envVars": {"NAME": "value"}}` → 204. They apply to every process and shell started afterwards; a later call overrides the names it gives and keeps the others. agentbox calls it when a box is created with variables |

Not implemented, answered as Connect `unimplemented`: `Process/Connect`, `Process/StreamInput`
and the directory watchers. A process ends when the request that started it does, unless the
request says otherwise ("Processes that outlive their call" below); it cannot be re-attached to.
Of envd's `/init` boxd reads `envVars` and ignores the other fields. `/metrics`,
`/envs`, access tokens and signed file URLs are not part of boxd.

Three request headers steer boxd. agentbox sets them and removes any a caller sent:

| Header | Effect |
| --- | --- |
| `X-Boxd-Session` | The session the caller believes it is talking to (above) |
| `X-Boxd-No-Terminal` | The request may not start anything on a terminal: `Process/Start` with `pty` and `GET /shell` answer "permission denied". agentbox sends it for a caller whose policy allows commands but not the interactive shell |
| `X-Boxd-Detach` | The process of this `Process/Start` runs on when the caller disconnects (below). agentbox sends it for requests of its E2B entrance only |

The E2B compatibility layer of agentbox forwards the official E2B SDKs to this protocol
(`docs/e2b-subset.md`): the process and filesystem services, `/files` and `/health`, never
`/init` or `/shell`. Set `e2b.envd_version: "0.5.7"` for this image: boxd serves what the SDKs
use up to that envd version and nothing newer.

### Processes that outlive their call

Since boxd 0.4.0. Without `X-Boxd-Detach` nothing changes: a process and its process group are
killed when the caller disconnects or the request's deadline (`Connect-Timeout-Ms`) passes. That
is what agentbox's own commands get (`ExecuteCommand`, `box_execute_command`, the `desktop_*`
tools).

The E2B SDKs send the same request for a foreground and for a background command; the only
difference is that the client stops reading and disconnects (`handle.disconnect()`, or the
program ends). envd keeps the process in that case and kills it only at the request's timeout
([`start.go`](../../reference/sources/e2b/envd/process_start.go)). With the header boxd does the
same:

| | Without the header | With `X-Boxd-Detach` |
| --- | --- | --- |
| The caller disconnects | Killed, with its group | Runs on. Its output is read and thrown away |
| The deadline passes (SDK: `timeout`; `0` is none) | Killed | Killed, also after the caller left |
| The process exits and leaves children | They keep running; their output pipes are closed after 0.5 s | They keep running, and keep their pipes |
| A process on a terminal (`pty`) | Killed with its call | The same: the header has no effect |

A process that runs on:

- is still in `Process/List` and is killed with `SendSignal` (the SDK's `commands.list`, `kill`);
- does not count as work for `/ping`: a box nobody talks to is still reaped as idle;
- ends with the box. boxd also kills every process it started when it is stopped, and when
  `/invocations` names another session than the one before;
- is one of at most 32. The next one is killed when its caller leaves, as without the header.

### Ended processes are collected

Since boxd 0.5.0. boxd is process 1 of the container, so a process whose parent has ended
becomes its child: a daemon that forks twice (`x11vnc -bg`), or what a command left running.
When such a process ends, boxd collects it. Before 0.5.0 it stayed in the process table as a
zombie (`<defunct>`), and a program that looks for a process by name still found it: the E2B
Desktop SDK's `stream.start()` after `stream.stop()` answered "Stream is already running".

The reaper never takes the exit status of a process boxd started itself; those are waited for
by pid, and their exit codes are what callers get. Three rules, in `internal/boxd/reaper.go`:

| Rule | What it rules out |
| --- | --- |
| Every process boxd starts is started while a lock is held for reading, from before the fork until its pid is in boxd's table. The reaper holds the same lock for writing while it looks and collects | A child that has ended before its pid is in the table |
| The reaper collects one pid at a time, and only a pid that is a zombie, a child of boxd and not in the table. It never waits for "any child" | Taking a child that boxd is about to wait for |
| A pid leaves the table only after boxd's own wait has collected the process. That wakes the reaper | A pid that is reused by an orphan while still in the table is collected one round later, not lost |

It runs when a child ends (`SIGCHLD`), not on a timer.

### Extra file roots

Since boxd 0.4.0. `BOXD_EXTRA_FILE_ROOTS` (or `-extra-file-roots`) is a list of directories
outside the workspace, separated by colons. Default: empty, and then nothing below applies. Set
it in the image (`ENV`), not per box. The desktop image sets `/tmp`, because the E2B Desktop SDK
takes a screenshot into `/tmp`, reads it and removes it.

| In an extra root | |
| --- | --- |
| `GET /files?path=/tmp/a.png` | The content of a regular file the user `box` can read |
| `Filesystem/Remove` | Removes one regular file. Not a directory, a symbolic link, a socket, a named pipe or a device |
| `POST /files`, `Stat`, `ListDir`, `MakeDir`, `Move` | Refused, as for any path outside the workspace |

- The path must be absolute. It is cleaned first, so `/tmp/../etc/passwd` is `/etc/passwd` and
  refused. A relative path is always the workspace's.
- Symbolic links are resolved by the kernel under the root (`os.Root`): a link inside the root
  that points outside it, to `/etc`, `/proc` or the workspace, is refused. A link that stays
  inside is followed for reading.
- boxd does not start when an entry is not an existing directory with an absolute path, or when
  it (or what it resolves to) is `/`, overlaps the workspace, or is, contains or lies in one of
  `/proc`, `/sys`, `/dev`, `/run`, `/var/run`, `/etc`, `/boot`, `/root`, `/home`, `/usr`, `/bin`,
  `/sbin`, `/lib`, `/lib64`, `/opt`, `/var/lib`, `/var/log`, the home directory, or the
  directory of the boxd binary. A wrong entry is never skipped.
- Who may call the file interfaces is unchanged: `box:files`, decided by agentbox. Whoever has it
  can read and remove every regular file in an extra root that `box` can. Do not keep keys there.

Why our own daemon and not the original envd: AWS's own sample notes that envd cannot start
commands on platform version V2
([agentcore-rl-toolkit](../../reference/sources/aws-sdk-and-tools/awslabs_agentcore-rl-toolkit_sandbox_e2b_README.md)).
We did not test the original envd (`docs/architecture.zh.md` §12 item 15); boxd starts commands on
V2 without any special handling. Keeping the same interface
means the daemon can be swapped back without changing agentbox.

`spec/envd/**/*.proto` are envd's interface definitions, copied unchanged from E2B
(Apache License 2.0; origin recorded in `reference/README.md`, saved under
`reference/sources/e2b/spec/envd`). `gen/` is generated from them with `make gen`.

## Build and test

```bash
make test                          # unit tests of the daemon
make image                         # linux/arm64, the AgentCore default
make image PLATFORM=linux/amd64    # only for a runtime created with the x86_64 architecture

# Options
docker buildx build --platform linux/arm64 \
  --build-arg WITH_FFMPEG=true \
  --build-arg EXTRA_PACKAGES="python3 nodejs" \
  -t agentbox-base .
```

The image must match the CPU architecture of the runtime: ARM64 unless the runtime was created
with x86_64 ([HTTP protocol contract](../../reference/sources/aws-agentcore-devguide/runtime-http-protocol-contract.md)).
An image may be at most 10 GB.

To build your own environment, start `FROM` this image, install what you need as `root`, and
switch back to `USER box`. Keep the entrypoint. [`../desktop`](../desktop/README.md) is a complete
example.

## Push to Amazon ECR

```bash
REGION=us-west-2
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
ECR=$ACCOUNT.dkr.ecr.$REGION.amazonaws.com

aws ecr create-repository --repository-name agentbox/base --region "$REGION"
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$ECR"

docker buildx build --platform linux/arm64 --provenance=false \
  -t "$ECR/agentbox/base:0.5.0" --push .
```

`--provenance=false` pushes one image manifest instead of an index with an attestation; that is
the form that was tested.

## Create the Runtime v2

First the execution role, which AgentCore assumes to pull the image and write logs. Code in a box
can obtain this role's credentials from the microVM's metadata service
([security best practices](../../reference/sources/aws-agentcore-devguide/runtime-security-best-practices.md)),
so it gets nothing beyond that
([permissions](../../reference/sources/aws-agentcore-devguide/runtime-permissions.md)):

```bash
cat > trust.json <<JSON
{"Version":"2012-10-17","Statement":[{"Effect":"Allow",
  "Principal":{"Service":"bedrock-agentcore.amazonaws.com"},"Action":"sts:AssumeRole",
  "Condition":{"StringEquals":{"aws:SourceAccount":"$ACCOUNT"},
               "ArnLike":{"aws:SourceArn":"arn:aws:bedrock-agentcore:$REGION:$ACCOUNT:*"}}}]}
JSON
cat > policy.json <<JSON
{"Version":"2012-10-17","Statement":[
 {"Effect":"Allow","Action":["ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"],
  "Resource":"arn:aws:ecr:$REGION:$ACCOUNT:repository/agentbox/*"},
 {"Effect":"Allow","Action":"ecr:GetAuthorizationToken","Resource":"*"},
 {"Effect":"Allow","Action":["logs:DescribeLogStreams","logs:CreateLogGroup"],
  "Resource":"arn:aws:logs:$REGION:$ACCOUNT:log-group:/aws/bedrock-agentcore/runtimes/*"},
 {"Effect":"Allow","Action":"logs:DescribeLogGroups","Resource":"arn:aws:logs:$REGION:$ACCOUNT:log-group:*"},
 {"Effect":"Allow","Action":["logs:CreateLogStream","logs:PutLogEvents"],
  "Resource":"arn:aws:logs:$REGION:$ACCOUNT:log-group:/aws/bedrock-agentcore/runtimes/*:log-stream:*"},
 {"Effect":"Allow","Action":["xray:PutTraceSegments","xray:PutTelemetryRecords",
  "xray:GetSamplingRules","xray:GetSamplingTargets"],"Resource":"*"},
 {"Effect":"Allow","Action":"cloudwatch:PutMetricData","Resource":"*",
  "Condition":{"StringEquals":{"cloudwatch:namespace":"bedrock-agentcore"}}}]}
JSON
aws iam create-role --role-name agentbox-runtime-execution --assume-role-policy-document file://trust.json
aws iam put-role-policy --role-name agentbox-runtime-execution \
  --policy-name agentbox-runtime-execution --policy-document file://policy.json
```

The request is [CreateAgentRuntime](../../reference/sources/aws-agentcore-api/control_API_CreateAgentRuntime.md).
What matters for a box:

| Field | Value | Why |
| --- | --- | --- |
| `platformVersion` | `V2` | Runtime v2. It is the default for a new runtime; say it anyway |
| `protocolConfiguration.serverProtocol` | `HTTP` | boxd serves `/ping` and `/invocations` on 8080 |
| `allowedPorts` | `[{"port": 8000}]` plus the application ports you want to expose | Without it the runtime has no session endpoint. 1 to 5 entries, ports 8000 to 12000, not 8443 |
| `networkConfiguration` | `PUBLIC` or a VPC | The network is a property of the environment, chosen by the administrator |
| `lifecycleConfiguration` | `idleRuntimeSessionTimeout`, `maxLifetime` (at most 28800 s) | agentbox enforces its own idle and absolute limits and stops sessions; set these at least as long as the environment's `default_idle_timeout` and `max_session_ttl` |
| `resourceConfigurations` | omit, or `[{"minimumMemoryInMiB": 8192}]` | The size of a box. Omitted: 2 vCPU, 8 GB, billed by use. With a value: a committed baseline and bursts up to four times it, at most 8 vCPU and 32 GB. An image above 2 GB compressed needs one |
| `hooksConfiguration` | omit, or the warmup hook on `/warmup` | Only for an image that sets `BOXD_WARMUP_COMMAND` |
| `authorizerConfiguration` | omit for IAM (default), or a custom JWT authorizer trusting agentbox's relay issuer | A runtime accepts IAM or JWT, not both. Only IAM was tested |
| `requestHeaderConfiguration` | allow `X-Amzn-Bedrock-AgentCore-Runtime-Custom-Agentbox-Identity` | Only if the environment sets `pass_identity: true` |
| `capacityProviderConfiguration` | omit | That selects Runtime Instances, which agentbox does not use |

```bash
cat > runtime.json <<JSON
{
  "agentRuntimeName": "agentbox_base",
  "agentRuntimeArtifact": {
    "containerConfiguration": { "containerUri": "$ECR/agentbox/base:0.5.0" }
  },
  "roleArn": "arn:aws:iam::$ACCOUNT:role/agentbox-runtime-execution",
  "platformVersion": "V2",
  "networkConfiguration": { "networkMode": "PUBLIC" },
  "protocolConfiguration": { "serverProtocol": "HTTP" },
  "allowedPorts": [ { "port": 8000 }, { "port": 8081 } ],
  "lifecycleConfiguration": { "idleRuntimeSessionTimeout": 900, "maxLifetime": 28800 },
  "tags": { "Project": "agentbox" }
}
JSON

aws bedrock-agentcore-control create-agent-runtime \
  --region "$REGION" --cli-input-json file://runtime.json
```

The runtime is `READY` after about three minutes: AgentCore starts the container once and takes
the snapshot that every session starts from. Use an AWS CLI or SDK release that knows
`allowedPorts`. To change the image or a setting, call `update-agent-runtime` with the whole
configuration; the `DEFAULT` endpoint follows the new version.

The role agentbox calls AgentCore with (its data-plane role) needs, on the runtime and on its
endpoint (`<runtime ARN>` and `<runtime ARN>/runtime-endpoint/DEFAULT`):
`bedrock-agentcore:InvokeAgentRuntime`, `bedrock-agentcore:StopRuntimeSession`, for the `command`
daemon mode `bedrock-agentcore:InvokeAgentRuntimeCommand`, and for the `boxd` daemon mode
`bedrock-agentcore:InvokeAgentRuntimeProxy`
([session endpoints](../../reference/sources/aws-agentcore-devguide/runtime-session-endpoints.md)).

## Register the environment in agentbox

In `agentbox.yaml`:

```yaml
environments:
  - name: tools
    backend: runtime
    version: "1"                 # change it when the runtime behind the name changes
    description: Custom image with git and ffmpeg.
    runtime:
      arn: arn:aws:bedrock-agentcore:us-west-2:111122223333:runtime/agentbox_base-abcdefghij
      qualifier: DEFAULT
      auth: iam                  # or jwt
      daemon: boxd               # or command
      daemon_port: 8000
      allowed_ports: [8000, 8081]
      ports: [8081]              # reachable through the sandbox domain
      workdir: /workspace
      pass_identity: false
    max_session_ttl: 8h
    default_idle_timeout: 15m
```

| `daemon` | Commands | Files | Shell | Ports | Needs in the image |
| --- | --- | --- | --- | --- | --- |
| `command` (default) | `InvokeAgentRuntimeCommand`, at most 3600 s | Through shell commands and `base64`, about 6 s per MiB written | No | No | The Runtime container contract (`/ping`, `/invocations`), `/bin/bash` and coreutils (`base64`, `cksum`, `tr`, `sleep`) |
| `boxd` | boxd over the session endpoint | boxd, streamed | Yes | Those in `ports` | boxd (this image) |

Which principals may use the environment is decided by policy, not here.

## What was measured on AgentCore

2026-12-16, us-west-2, platform version V2, IAM inbound authentication, through a real agentbox
server (`backend/internal/app/live_runtime_test.go`). A box had 2 vCPU, 8 GB memory and a 10 GB
disk.

| | `command` | `boxd` |
| --- | --- | --- |
| Create a box (a new session) | 5 to 10 s | 1.6 to 2.5 s |
| A short command, round trip | 0.13 to 0.4 s | 0.2 to 0.8 s the first time, then about 40 ms to the first output |
| Write, read a 3 MiB binary file | 19 s, 0.5 s | 0.2 s, 0.2 s |
| A command of 150 s on a runtime with a 60 s idle timeout | Finished in the same session | Finished in the same session |
| A session left alone for 105 s on that runtime | Reaped; the box is reported as ended | Reaped; the box is reported as ended |

- **A session that has ended is replaced silently.** A later request with the same session id, or
  to the same session endpoint address, is answered by a new, empty session; the endpoint did not
  answer 404. agentbox detects it (a marker file in `command` mode, the session header in `boxd`
  mode) and ends the box.
- **`command` mode output.** One event per line. A command that prints fast gets some lines out
  of order (about 90 of 200,000), and output still in the pipe when the command exits is lost
  (up to 64 KiB). agentbox reads files as one line with a checksum and pauses 0.2 s after a
  command; the order of lines of a caller's own fast output is not guaranteed. `boxd` mode has
  neither problem.
- **The session endpoint** is `https://<id>.runtime.bedrock-agentcore.<region>.on.aws`, a port is
  `https://<port>--<id>...`, and requests signed with SigV4 (service `bedrock-agentcore`, the hash
  of an empty payload) were accepted for GET, POST with a body, a Connect server stream, server-sent
  events and a WebSocket. A port that is not in `allowedPorts` is 403, one nobody listens on 502.
- **Through the session endpoint**: a 128 MiB upload in one request, an upload of unknown length
  (chunked), 16 MiB files in both directions, 8 MB of command output and 16 commands at once all
  passed; no limit was reached. Streams longer than 150 s were not tested.
- **Headers.** The application sees an internal `Host`, an `x-amzn-requestid`, its own cookies and
  custom headers, and no credentials. `X-Amzn-Bedrock-AgentCore-Runtime-Custom-Agentbox-Identity`
  reached boxd through the session endpoint once it was in the runtime's header allow list
  (`pass_identity`).

Not tested: a runtime with JWT inbound authentication, a VPC network, the x86-64 architecture, the
original envd, and streams of an hour. `POST /init` and `X-Boxd-No-Terminal` (boxd 0.3.0) were
also verified in a session on AgentCore, with the unmodified E2B SDK 2.68.0 (2026-12-16).
`X-Boxd-Detach`, the extra file root `/tmp` (boxd 0.4.0) and the collecting of ended processes
(boxd 0.5.0) were verified in sessions of the desktop image, with the unmodified E2B Desktop SDKs
for Python and JavaScript (2026-12-17; `docs/e2b-compat-evaluation.zh.md` §8.2). The base image
itself was not pushed or deployed after 0.3.0.

A port preview that serves files with `python3 -m http.server`, as the examples do, needs Python
in the image: build with `--build-arg EXTRA_PACKAGES=python3`.
