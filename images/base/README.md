# agentbox base image

A container image for custom agentbox environments on **Amazon Bedrock AgentCore Runtime v2**
(microVM sessions; never Runtime Instances). It is a Debian 13 userland with common tools,
`boxd`, a small static Go daemon, and `boxd-init`, the program that starts it and can mount a
shared workspace for a box ("A mounted workspace" below). Verified on AgentCore on 2026-12-16
and 2026-12-18 (us-west-2); what was measured is at the end of this page.

| Port | What it serves | Who calls it |
| --- | --- | --- |
| 8080 | The Runtime HTTP container contract: `GET /ping`, `POST /invocations`, and `POST /warmup` for the optional build warmup hook | AgentCore |
| 8000 | The box protocol: processes, files, the interactive shell, `GET /health`, `POST /init` | agentbox, through the runtime's session endpoint |

- `/ping` answers `HealthyBusy` while a process or a shell is running, so AgentCore does not
  reap the session as idle in the middle of a long command, and `Healthy` otherwise.
- `/invocations` is the box initialisation. agentbox calls it when it creates a box and again
  on every retry, so it is repeatable: it makes sure the workspace exists and remembers the
  session the caller names (`{"action":"init","session":"<id>"}`). With a `workspace` member it
  also mounts the box's workspace ("A mounted workspace" below). The answer says which:
  `"workspace":"local"` or `"mounted"`.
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
  The command has 100 seconds; a failure is logged and does not fail the runtime. With or without
  a command, the hook also runs the programs of a mount once (about 8 s), so create the runtime
  with the hook when boxes of it will mount a workspace.
- The box protocol is a subset of the interface of E2B's envd: the `process.Process` and
  `filesystem.Filesystem` Connect services and `/files`. On top of it `GET /shell` is a
  terminal over WebSocket.
- boxd authenticates nothing. The box protocol is reachable only through the session endpoint,
  where AgentCore requires SigV4 or a JWT on every request
  ([session endpoints](../../reference/sources/aws-agentcore-devguide/runtime-session-endpoints.md)).
  Do not publish port 8000 any other way.
- Everything a box runs is the non-root user `box` (uid 1000): boxd, every command, the shell.
  The image starts as root for `boxd-init` alone, which is process 1, starts boxd as `box` with
  no capability and `no_new_privs`, and stays to mount a workspace when asked. The file
  interfaces are confined to `/workspace`: a path outside it, or one that leaves it through a
  symbolic link, is refused.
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
| Run code in the interpreter of the box | `POST /code` ("Code" below). Since boxd 0.8.0 |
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
use up to that envd version and nothing newer. `/code` is not forwarded either.

### Code

Since boxd 0.8.0. `POST /code` runs Python in one interpreter that boxd keeps for the box, so
what one call defines (variables, imports, functions) is there for the next. agentbox calls it for
`BoxService.ExecuteCode` and the `box_execute_code` tool when the environment says which
interpreter the image has (`runtime.code`, "Register the environment" below).

```
POST /code  {"language":"python","command":["python3"],"code":"…","clearContext":false,"timeoutSeconds":300}

200 application/x-ndjson, one JSON object per line, output as it is printed:
  {"stdout":"<base64>"}   {"stderr":"<base64>"}   {"keepalive":true}
  {"exit":{"code":0,"error":"","restarted":false,"seconds":0.12}}        the last line

400 a request that is not one (no code, code over 1 MiB, a time limit over 3600 s)
422 {"code":"language_not_supported","message":"…"}        only python
422 {"code":"interpreter_not_available","message":"…"}     the command is not in the image
```

| | |
| --- | --- |
| The interpreter | `command`, started on the first call, as the user `box`, in the workspace (the directory commands start in). One per box. Its standard input is `/dev/null` |
| The code | Travels in the request and is handed to the interpreter over a pipe. It is never written to a file: nothing appears in the workspace or in `/tmp` |
| State | Kept from call to call. `clearContext: true` starts a new interpreter before the code runs. A new interpreter is also started when the old one died or `command` changed |
| The last expression | Its value is printed (`repr`), as in a notebook, unless it is `None`. `_` holds it |
| An exception | The traceback on standard error, exit code 1. The state stays |
| `sys.exit(n)` | Ends the call with exit code `n`, not the interpreter. The state stays |
| The time limit | `timeoutSeconds` (default 300, at most 3600). The code is interrupted (`KeyboardInterrupt`): exit code -1, `error` "timed out after …", the state stays. Code that does not stop within 3 s is killed with everything it started; the next call gets a new interpreter and the exit says `"restarted":true`. The same happens when the caller goes away |
| Output | Standard output and standard error apart, in order within each, sent as it is printed. Children of the code write to the same two streams. At most 8 MiB per call; the rest is dropped and standard error ends with `[output truncated after 8388608 bytes]` |
| One at a time | Calls of one box run one after another |
| Charts | `MPLBACKEND=Agg` is set: matplotlib draws without a display. `plt.show()` shows nothing; save the figure (`plt.savefig("chart.png")`) and read the file with `GET /files` |
| Activity | A box is busy while code runs, not while an interpreter waits for the next call |
| The end | The interpreter and what it started end with the box, and before a mounted workspace is flushed |

Not there, compared with a notebook kernel: IPython magics (`%pip`, `!ls`), rich results (an
image or a table as the value of a cell), `input()`, and `await` at the top level. Install a
package with a command (`pip install …`), or from code with `subprocess`.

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

Since boxd 0.5.0. A process whose parent has ended becomes a child of boxd: a daemon that
forks twice (`x11vnc -bg`), or what a command left running. Up to 0.5.0 that was because boxd
was process 1 of the container; since 0.6.0 `boxd-init` is, and boxd asks the kernel for the
orphans among its own descendants instead (`PR_SET_CHILD_SUBREAPER`). The effect is the same.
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

`boxd-init` collects what ends on the root side: boxd itself, the mount helper, and the
programs the helper leaves running. It waits for "any child" in one place and hands a status to
whoever started that process (`internal/boxinit/procs.go`); no process of the box user ever
becomes its child, because boxd adopts those.

### A mounted workspace

Since boxd 0.6.0. By default `/workspace` is a directory of the box's own disk and is gone
with the box. A box can instead be created with one **Amazon EFS access point** mounted there,
read-write, as a real file system: what the box writes is in the file system at once, and what
another client of the same access point writes is in the box at once. agentbox sends this
for a `CreateBox` that carries a workspace grant, replaces the credentials while the box
lives and flushes the box before stopping it (`docs/usage.md`, "A shared workspace"); the
contract below is what it sends.

```
POST /invocations                      (the initialisation, through InvokeAgentRuntime)
{"action":"init","session":"<runtime session id>",
 "workspace":{
   "type":"efs",
   "fileSystem":"fs-0123456789abcdef0",
   "accessPoint":"fsap-0123456789abcdef0",
   "region":"us-west-2",
   "refreshKey":"<optional: 32 to 128 characters of A-Z a-z 0-9 _ ->",
   "credentials":{"accessKeyId":"ASIA…","secretAccessKey":"…","sessionToken":"…",
                  "expiration":"2026-12-18T03:00:00Z"}}}

200 {"status":"ready","daemon":"boxd","version":"0.6.0","workdir":"/workspace","workspace":"mounted"}
200 {"status":"error","daemon":"boxd","version":"0.6.0","code":"workspace_access_denied","message":"…"}
```

| | |
| --- | --- |
| What is mounted | `mount.efs fs-…:/ /workspace -o tls,iam,nosuid,nodev,awsprofile=boxd-workspace,accesspoint=fsap-…,region=…`, through EFS Endpoints on port 443 (`connection_mode = endpoint`). The runtime stays in `PUBLIC` network mode; nothing is added to a VPC or a security group |
| What a request can choose | The file system, the access point and the region, each matched against the form of such an identifier. Not the target, not an option, not a command: a request with any other member is refused (`workspace_invalid`), and nothing of it reaches a shell |
| The answer | Always status 200. `"status":"ready"` with `"workspace":"mounted"` when the mount was made, `"local"` when none was asked for. `"status":"error"` with a `code` otherwise. Read it: AgentCore passes on the body of a 200 only (any other status arrives as `424 RuntimeClientError: Received error (<status>) from runtime`, without the body), and a daemon older than 0.6.0 ignores `workspace` and answers `ready` without a `workspace` member |
| A failed mount | Is never replaced by the local directory. The session is not initialised: every later request of the box protocol that names it is answered `410 session-mismatch`. Nothing stays mounted and the credentials are removed. The same request may be sent again |
| Once per box | The first initialisation settles the box for good: no workspace, or this one for this session. Afterwards a request for a workspace in a box that has none, for another access point, file system or region, or for another session is `workspace_refused`, and so is an initialisation without the workspace in a box that has one. An exact repeat (agentbox's retry) is answered `ready` without mounting again |
| Credentials | Temporary credentials of a role that may do `elasticfilesystem:CreateMountSession` and, under both `elasticfilesystem:` and `elasticfilesystem-endpoint:`, `ClientMount` and `ClientWrite`, narrowed by a session policy to this one access point. Long-term keys (no session token) are refused |
| Ownership | The access point's enforced POSIX user. Use uid and gid 1000, the box user's |

| `code` | Meaning |
| --- | --- |
| `workspace_invalid` | Malformed, or a member or value that is not allowed. Nothing was done |
| `workspace_refused` | Well formed and not allowed now (the row "Once per box"; a refresh without the box's key) |
| `workspace_access_denied` | The file system refused these credentials for this access point |
| `workspace_mount_timeout` | The mount did not finish in 45 s |
| `workspace_mount_failed` | The mount failed for another reason; the runtime's log has the helper's last lines |
| `workspace_unsupported` | The image cannot mount: started with another user than root, built with `WITH_EFS=false`, or `BOXD_ROOT` is not `/workspace` |

**Who can ask.** The contract port is where AgentCore delivers `InvokeAgentRuntime`, which only
the role agentbox calls AgentCore with may call. A process in the box can reach the port too:
AgentCore's own calls arrive from `127.0.0.1` (measured), so boxd cannot tell them apart by
address. It does not have to: the first initialisation has happened before any command of the
box runs, and it is the only one that can decide anything. Do not call `/invocations` for a
session before agentbox does.

**What runs as root, and for how long.**

| Program | Runs | Does |
| --- | --- | --- |
| `boxd-init` | The whole life of the box, as process 1 | Starts boxd through a stage that gives up root for good (ids 1000, one group, every capability set and the bounding set empty, `no_new_privs`) and checks that it has before becoming boxd. Then serves one socket pair that only boxd holds: one JSON message in, one out (`internal/initwire`). Collects ended children. On `workspace-flush` stops the processes of the box user, writes the workspace out and unmounts it (below). On `SIGTERM` (AgentCore sends it when the session is stopped) without a flush before it: ends every process of the box user at once, calls `sync` and unmounts, for as long as the platform leaves |
| `mount.efs` (Python), `openssl`, `mount.nfs4` | About 1 s, once, at the first initialisation | The mount. Fixed command line and environment (`PATH` of system directories, `HOME=/root`) |
| `efs-proxy` | From the mount to the end of the box | amazon-efs-utils' TLS proxy between the kernel's NFS client and the EFS Endpoint, on a loopback port |
| `amazon-efs-mount-watchdog` (Python) | From the mount to the end of the box | amazon-efs-utils' own: signs a new client certificate every hour from the credentials file and restarts the proxy if it ends. Started by `boxd-init`, and started again if it ends. Measured: 29 MiB, 3 s of processor time in 29 minutes |

boxd itself never has a privilege. It passes the `workspace` member to `boxd-init` as it came,
does not decode or log it, and overwrites its copies when the request is answered. Because the
credentials pass through it, boxd under `boxd-init` makes itself undumpable: another process
of the user `box` can neither attach to it nor read its memory or its descriptors through
`/proc`. Its end of the socket is closed for every process it starts.

**Where the credentials are.** In `/root/.aws/credentials` (mode 600; `/root` is 700), the
only place the mount helper and its watchdog read them from. The helper also writes a
certificate request that holds the access key id, the session token and a signature (not the
secret key) under `/run/efs`, readable by everybody; `boxd-init` therefore owns `/run/efs` and
`/var/log/amazon/efs` with mode 700. They are not in the environment or on the command line
of any process. The user `box` can read none of it (measured, table below).

**The metadata service.** Code in a box can read the credentials of the runtime's execution
role (above). That role must have no file system permission at all. Then they open nothing:
mounting with them was tried as root and refused by the file system.

**New credentials.** The credentials must stay valid for as long as the box lives. They are
not checked on each read or write, but the connection to the file system is made again from
time to time (it happened after 40 and after 76 minutes in two test boxes and not once in
three hours in two others, and it happens whenever the proxy is restarted), and each
time the file system checks the client certificate, which the mount helper signed with the
credentials. With credentials that have expired since, every access to `/workspace` then fails
("Permission denied", or it hangs: the mount is `hard`) until a certificate signed with valid
ones is there. Two ways to keep a box working:

- Give it credentials that outlive it. The watchdog signs a new certificate every hour from
  the same file.
- Replace them before they expire: send the same body with `"action":"workspace-refresh"`:
  the same session, file system, access point and region, new `credentials`, and the
  `refreshKey` of the first initialisation. `boxd-init` replaces the credentials file and
  removes the current certificate, and the watchdog signs a new one within about a second;
  the mount is not touched. Replacing the file alone is not enough (measured): the next
  connection is still made with the old certificate.

Without the right key, or in a box whose initialisation carried none, the
refresh is `workspace_refused`: that is what keeps the box user, who can reach the port, from
replacing the credentials of the mount. The key is kept as a SHA-256 in `boxd-init` only.

**The end of a mounted box** (boxd 0.7.0). Stopping the session is not enough: the box is gone
a few seconds after `StopRuntimeSession`, before what programs wrote without `fsync` is in the
file system (see the measurements below). The caller therefore asks for the write-out first and
stops the session after the answer:

```
POST /invocations
{"action":"workspace-flush","session":"<runtime session id>",
 "workspace":{"refreshKey":"<the key of the initialisation>"},
 "timeoutSeconds":120}

200 {"status":"flushed","daemon":"boxd","version":"0.7.0","seconds":35.1}
200 {"status":"error","daemon":"boxd","version":"0.7.0","code":"workspace_flush_timeout","message":"…"}
```

| | |
| --- | --- |
| Who may ask | Checked like `workspace-refresh`: the request names the session of the box and carries its refresh key, and nothing else in `workspace` (any other member is `workspace_invalid`). A wrong key, another session, a box without a mount or without a key: `workspace_refused`, and nothing is stopped |
| `timeoutSeconds` | 1 to 300; without it 120. Anything else is `workspace_invalid` |
| What happens | 1. The box ends: every request of the box protocol is answered 410 with `X-Boxd-Error: workspace-flushed`, and an `init` or a `workspace-refresh` is `workspace_refused`. 2. `boxd-init` sends `SIGTERM` to every process of the box user except boxd, waits up to 3 s, sends `SIGKILL` to what is left and waits up to 2 s. 3. `syncfs` on `/workspace`; if a process was still there (one that is closing a big file waits for that file's write-out and cannot be killed meanwhile), it is waited for and `syncfs` runs once more. 4. The workspace is unmounted; if something still holds it, it is detached instead. The proxy is ended and the credentials file removed |
| The answer | Always status 200. `flushed` with `seconds`, the time steps 2 to 4 took. `workspace_flush_timeout`: not done in `timeoutSeconds`; the write-out goes on in the box. `workspace_flush_failed`: `syncfs` or the unmount failed |
| Repeating it | Safe. After `flushed`: `flushed` again with `seconds` 0. After `workspace_flush_timeout`: the request waits for the write-out that is still running, it does not start another. After `workspace_flush_failed`: it is tried again. Two requests at once are served one after the other |
| Afterwards | boxd keeps running and answers `/ping` until the session is stopped. `SIGTERM` then finds nothing mounted and ends at once |
| What "no loss" means | Every byte a program had handed to the kernel (`write` returned) before the program was stopped is in the file system when the answer is `flushed`. What a program still held in its own buffers is not: a program that handles `SIGTERM` has the 3 s to write it |

Without a flush the end of the session is what it was: `SIGTERM`, every process of the box user
killed at once, `sync`, unmount, for as long as the platform leaves. That is the last resort,
not the way to end a mounted box.

**What the box user cannot do** (each tried as uid 1000 in a mounted box on AgentCore,
2026-12-18):

| Attempt | Result |
| --- | --- |
| `umount`, `umount -l`, `mount -o remount`, `mount --bind` | Operation not permitted |
| `mount.efs` or `mount -t efs` with another access point | "only root can run this command" |
| `mount -t nfs4` / `mount.nfs4` to the proxy's loopback port | Refused (`mount.nfs` has no set-user-id bit in the image, and `no_new_privs` would void it) |
| `unshare -m`, `nsenter -t 1 -m`, `chroot` | Operation not permitted |
| `unshare -Urm` (a user namespace), then an NFS mount | Operation not permitted. A bind mount inside that private namespace works and reaches nothing new |
| `su`; the image's set-user-id files | No effect: `no_new_privs` |
| Read `/root/.aws/credentials`, `/run/efs`, `/var/log/amazon/efs`, `/etc/amazon/efs/privateKey.pem` | Permission denied |
| Environment, `/proc/1/environ`, `/proc/<efs-proxy>/environ` | No credential in the environment; the others: permission denied |
| boxd: `/proc/<boxd>/{environ,fd,mem}`, `ptrace`, `process_vm_readv` | Permission denied (undumpable) |
| Signals to `boxd-init`, `efs-proxy`, the watchdog; `pidfd_getfd`; `open_by_handle_at` | Operation not permitted |
| `/invocations` on the loopback address that does not name the session: a workspace, a refresh, no workspace | `workspace_invalid`, `workspace_invalid`, `workspace_refused` |
| The same naming the box's own session (or another one): another access point, a `target` or `options` member, `workspace-refresh` with a guessed key | `workspace_refused`, `workspace_invalid`, `workspace_refused` |
| `/warmup` on the loopback address | The mount helper's warmup is refused once the box is initialised |
| In a box created without a workspace: `/invocations` with one, from inside and from outside | `workspace_refused`; `/workspace` stays local |
| The metadata service | The execution role's credentials are readable; they have no file system permission |
| The proxy's loopback port | A connection is accepted. Behind it is the TLS session of this box's own access point and nothing else |
| `/workspace/..`, a symbolic link out of the workspace | The box's own root directory; a link that points nowhere |

From outside the box: credentials narrowed to access point A were refused for access point B
(`workspace_access_denied`), and the execution role was refused for any.

**What this does not do.** It does not hide the workspace from the box's own root programs,
and a box whose `boxd-init` were broken into would hold credentials for its own access point
and no other: the boundary is IAM and the access point, outside the microVM. Writing thousands
of small files is slow on any network file system (below); build in `/tmp` and keep caches out
of `/workspace`.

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
make test                          # unit tests of boxd and boxd-init
make test-root                     # the tests that need root (the privilege drop), in a container
make image                         # linux/arm64, the AgentCore default
make image PLATFORM=linux/amd64    # only for a runtime created with the x86_64 architecture

# Options
docker buildx build --platform linux/arm64 \
  --build-arg WITH_FFMPEG=true \
  --build-arg EXTRA_PACKAGES="python3 nodejs" \
  -t agentbox-base .

# Without amazon-efs-utils (about 30 MB less, compressed): the image refuses a workspace
docker buildx build --platform linux/arm64 --build-arg WITH_EFS=false -t agentbox-base .

# The data variant: Python with pinned packages, for an environment that runs code
make image-data                    # --build-arg PYTHON_DATA=true, tag <TAG>-python3-data
```

**The data variant** (`PYTHON_DATA=true`) is for an environment whose boxes run code ("Code"
above) the way a Code Interpreter box does: an agent expects pandas and matplotlib to be there.

- The packages are those of [`requirements-data.txt`](requirements-data.txt), every one pinned,
  dependencies included: numpy, pandas, scipy, matplotlib, seaborn, scikit-learn, sympy, networkx,
  pillow, openpyxl, xlrd, XlsxWriter, python-docx, python-pptx, pypdf, pdfplumber, requests,
  httpx, beautifulsoup4, lxml, PyYAML, Jinja2, tabulate, tqdm. Left out for their size: pyarrow,
  polars, duckdb, statsmodels, plotly (so pandas reads no Parquet). Code Interpreter has about
  280 packages; this is the part agents use most, not a copy.
- They are in a virtual environment, `/opt/python`, first on `PATH`: `python3` and `pip` of a
  command, of the shell and of `runtime.code` are its own. The system's Python, which the mount
  helper runs on, stays as Debian ships it. The environment belongs to `box`, so `pip install`
  works in a box, for that box.
- `MPLBACKEND=Agg` is set in the image: matplotlib draws into files, also in a command.
- `BOXD_WARMUP_COMMAND` runs [`warmup-data.py`](warmup-data.py), which imports the packages and
  uses the common ones once. **Create the runtime with the `/warmup` hook.** Measured: the first
  import of numpy, pandas, scipy, scikit-learn, pillow, openpyxl, requests and matplotlib in a
  new box took 29.5 s without what the hook reads, and 1.8 to 3.7 s with it.
- The build fails when a pin does not install from a wheel, when `pip check` finds a conflict, or
  when the warmup script cannot import a package or draw a chart as `box`.

The image must match the CPU architecture of the runtime: ARM64 unless the runtime was created
with x86_64 ([HTTP protocol contract](../../reference/sources/aws-agentcore-devguide/runtime-http-protocol-contract.md)).
An image may be at most 10 GB.

To build your own environment, start `FROM` this image, install what you need, and end with
`USER root`: the image must start as root for `boxd-init`, which runs everything else as `box`.
Keep the entrypoint. An image that ends with `USER box` still works and cannot mount: `boxd-init`
then becomes boxd at once. To run a program of the image by hand as the box does, use
`docker run --user box --entrypoint …`. [`../desktop`](../desktop/README.md) is a complete
example.

amazon-efs-utils 4.0.1 comes from AWS's package repository for Debian 13
(`amazon-efs-utils.aws.com`); the build checks the repository's signing key against a digest in
the Dockerfile and fails when it changed. It brings Python 3, so `EXTRA_PACKAGES=python3` is no
longer needed for the port preview below. Compressed size in Amazon ECR: 79.0 MB without it,
109.5 MB with it (232 MB and 327 MB unpacked), 308.3 MB for the data variant.

## Push to Amazon ECR

```bash
REGION=us-west-2
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
ECR=$ACCOUNT.dkr.ecr.$REGION.amazonaws.com

aws ecr create-repository --repository-name agentbox/base --region "$REGION"
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$ECR"

docker buildx build --platform linux/arm64 --provenance=false \
  -t "$ECR/agentbox/base:0.8.0" --push .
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

### The role of a mounted workspace

Only for boxes with a mounted workspace. The execution role above stays as it is: no file
system permission. The credentials a box gets come from a second role, which whoever sends the
initialisation assumes with a session policy for one access point:

```bash
FS=arn:aws:elasticfilesystem:$REGION:$ACCOUNT:file-system/fs-0123456789abcdef0
cat > mount-policy.json <<JSON
{"Version":"2012-10-17","Statement":[
 {"Effect":"Allow","Action":"elasticfilesystem:CreateMountSession","Resource":"$FS"},
 {"Effect":"Allow","Action":["elasticfilesystem:ClientMount","elasticfilesystem:ClientWrite",
   "elasticfilesystem-endpoint:ClientMount","elasticfilesystem-endpoint:ClientWrite"],
  "Resource":"$FS",
  "Condition":{"ArnLike":{"elasticfilesystem:AccessPointArn":
    "arn:aws:elasticfilesystem:$REGION:$ACCOUNT:access-point/*"}}}]}
JSON
# The session policy of one box: the same two statements, the second with
#   "Condition":{"ArnEquals":{"elasticfilesystem:AccessPointArn":"<the access point's ARN>"}}
```

- `CreateMountSession` must be allowed without the access point condition: the condition key is
  not present on that action, and a mount whose only statement for it carries the condition
  fails with "could not reach its mount target".
- Never `elasticfilesystem:ClientRootAccess`.
- The `ArnLike` on the role itself means the role can never mount the file system without an
  access point, also when a session policy is forgotten.
- Access points: one per workspace, with the root directory of that workspace, an enforced
  POSIX user of 1000:1000, and creation permissions 1000:1000 0755.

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
| `hooksConfiguration` | omit, or the warmup hook on `/warmup` | For an image that sets `BOXD_WARMUP_COMMAND`, and for any runtime whose boxes mount a workspace |
| `authorizerConfiguration` | omit for IAM (default), or a custom JWT authorizer trusting agentbox's relay issuer | A runtime accepts IAM or JWT, not both. Only IAM was tested |
| `requestHeaderConfiguration` | allow `X-Amzn-Bedrock-AgentCore-Runtime-Custom-Agentbox-Identity` | Only if the environment sets `pass_identity: true` |
| `capacityProviderConfiguration` | omit | That selects Runtime Instances, which agentbox does not use |

```bash
cat > runtime.json <<JSON
{
  "agentRuntimeName": "agentbox_base",
  "agentRuntimeArtifact": {
    "containerConfiguration": { "containerUri": "$ECR/agentbox/base:0.8.0" }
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
      code:                      # optional: the boxes also run code ("Code" above)
        python: {command: [python3]}
        timeout: 300s            # one call; default 300s, at most 1h
    max_session_ttl: 8h
    default_idle_timeout: 15m
```

`code` needs `daemon: boxd`, boxd 0.8.0 or later and the interpreter in the image. With it a box
reports `capabilities.execute_code` and agents get `box_execute_code` for it. With `code` on an
image that has no `/code` or no such command, the call is answered `FAILED_PRECONDITION` with
`interpreter_not_available`; nothing else of the box is affected.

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
- **Code** (boxd 0.8.0, image `0.8.0-python3-data`, 2026-12-18, on the test runtime
  `agentbox_tools_mnt` with the `/warmup` hook, the server run locally against it). Creating a box
  took 1.7 to 2.5 s (1.6 to 1.8 s with the 109.5 MB image `0.7.0` on the same runtime the same
  hour: the 200 MB of packages do not show). The first call of a box, which starts the
  interpreter, took 0.09 to 0.17 s; later calls about 35 ms. The interpreter is Python 3.13.5 as
  uid 1000 in `/workspace`. State across calls, an exception (exit 1, state kept), the time limit
  (5 s: interrupted after 5.04 s, state kept), `clear_context`, a chart saved as PNG and read back
  through `ReadFiles` (19,019 bytes) and an `.xlsx` written by pandas all passed. Not measured: a
  box with a mounted workspace (code starts in the same directory as commands, which is the mount
  point), and the live `tools` runtime.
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

### A mounted workspace

2026-12-18, us-west-2, three runtimes made for this test (`agentbox_tools_mnt`,
`agentbox_tools_mnt_nowarm`, `agentbox_desktop_mnt`; `PUBLIC` network mode), two access points
of one file system with the enforced user 1000:1000, and a pod in the cluster that has the same
file system mounted through a mount target. These measurements were made before agentbox sent a
workspace: the initialisation was sent with `InvokeAgentRuntime` by a test program, the commands went through
the session endpoint to boxd as agentbox's do.

- **The mount.** `findmnt` in the box: `/workspace 127.0.0.1:/ nfs4
  rw,nosuid,nodev,relatime,vers=4.1,rsize=1048576,wsize=1048576,hard,noresvport,proto=tcp,port=…`,
  on the tools image and on the desktop image. A file written in the box was in the pod at once
  and the other way round, owned by 1000:1000 on both sides. On the desktop image an editor
  saved a file there from its dialog and `sanddesk screenshot --out` wrote a PNG there; the
  desktop's own state stayed on the box's disk.
- **Time to a first command** (create the session with the mount, then one command; 22 new
  sessions each, the test program in the same region):

  | | p50 | p95 | max |
  | --- | --- | --- | --- |
  | Runtime with the `/warmup` hook, no mount | 2.1 s | 2.4 s | 3.3 s |
  | Runtime with the hook, mount | 3.0 s | 3.9 s | 4.2 s |
  | Runtime without the hook, no mount | 1.8 s | 2.1 s | 2.2 s |
  | Runtime without the hook, mount | 2.5 s | 10.3 s | 15.2 s |

  Same image on both runtimes. A mount adds about 0.8 s. Without the hook 6 of the 22
  initialisations with a mount took 6 to 14 s, and not only the first ones; with it none took
  more than 3.4 s, the first sessions of a new runtime version included. The mount itself,
  timed in `boxd-init` over all the sessions of the day: with the hook 0.5 to 2.0 s (median
  0.8 s); without it a median of 1.0 s and about one in five over 3 s, up to 20 s. The hook's
  rehearsal of the mount helper takes 8 to 11 s of the 120 s the platform allows. On the
  desktop image (with its hook, 12 sessions) the initialisation with a mount took a median of
  3.6 s, and 8 to 9 s for the first two; without a mount it takes 1.6 s there.
- **Refused.** Credentials narrowed to one access point were refused for the other in 8 s
  (`workspace_access_denied`); the session was not initialised (410 afterwards). The table of
  attempts by the box user above was run twice, on the first and on the last image.
- **Speed**, `/workspace` against `/tmp` in the same box:

  | | `/workspace` | `/tmp` |
  | --- | --- | --- |
  | `git clone --depth 1` of a repository of 78 files | 6.5 s | 0.4 s |
  | `git commit` of one file | 0.5 s | |
  | Create 1000 files of 1 KiB | 14.9 s | 0.05 s |
  | `ls -lR` of them; read them all | 0.35 s; 3.3 s | |
  | `git init`, `add` and `commit` of the 1000 | 35.7 s | 0.14 s |
  | Write 64 MiB and `fsync`; read it back | 0.26 s; 0.60 s | 0.21 s |
  | 20 saves the way an editor does (write, `fsync`, rename) | 0.36 s | |
  | `rm -rf` of the 1000 | 13.8 s | |

- **Writes in flight when the session is stopped.** `StopRuntimeSession` reaches `boxd-init`
  as `SIGTERM`, and the box is gone a few seconds later. Everything a program had `fsync`ed
  was in the file system each time (six runs). A program that appended 1 MiB at a time as fast
  as it could, without `fsync`, lost the end of its file: 88 to 310 MiB of 740 to 1000 MiB
  written, and in three runs the last small file was there and empty. A slower writer (one run, 490 MiB in 13 s) lost nothing.
  `sync` in `boxd-init` did not finish in the runs that lost data.
- **`workspace-flush` before the stop** (boxd 0.7.0, image `0.7.0-mnt.9`; the two test runtimes
  are registered with an idle timeout of 900 s and a maximum lifetime of 28800 s). The same
  writer at full speed, 1 MiB per `write`, never `fsync`; `workspace-flush` sent 8 to 15 s into
  the writing, `StopRuntimeSession` after the answer; the file then read through a second box
  on the same access point (another NFS client). "Handed to the kernel" is the sum of what
  `write` returned: the writer counted it, wrote the count into the workspace from its
  `SIGTERM` handler (also without `fsync`) and printed it on its output after every `write`.

  | Run | Handed to the kernel | In the file system afterwards | `seconds` of the flush |
  | --- | --- | --- | --- |
  | Tools image, 10 s | 2,099,249,152 | 2,099,249,152 | 35.1 |
  | Tools image, 8 s | 2,051,014,656 | 2,051,014,656 | 35.2 |
  | Tools image, 15 s | 2,329,935,872 | 2,329,935,872 | 34.5 |
  | Tools image, 10 s, the writer does not handle `SIGTERM` | at least 2,145,386,496 (the last count the caller saw) | 2,145,693,696 | 34.8 |
  | Desktop image, 10 s | 2,108,686,336 | 2,108,686,336 | 35.0 |
  | Tools image, a slow writer (1 MiB every 0.5 s, 13 s) | 27,262,976 | 27,262,976 | 0.34 |
  | Tools image, 10 s, **no flush**, the stop alone | at least 2,181,038,080 | 1,149,845,504 | (no flush; `sync` on `SIGTERM` did not finish) |

  Nothing was lost in the six runs with a flush, and the count file was there each time; the
  run without one lost 983 MiB. Where the time goes, from `boxd-init`'s log of each heavy run:
  about 5 s to stop the writer (it does not end on `SIGKILL` at once: it is closing its file
  and waits for the write-out), then `syncfs` for 29.2 to 30.0 s, with 1.27 to 1.31 GiB under
  write-back when it began and under 100 kB when it returned, then the unmount in 0.2 s, never
  detached. `syncfs` is therefore what waits for the data: the unmount after it had nothing left
  to write. The box has 8 GiB of memory and the kernel's default `dirty_ratio` of 20, which is
  what bounds the data in flight; it reached the file system at about 43 MiB/s through the
  Endpoint. A flush of a box that writes as fast as it can thus takes about 35 s, and the
  default limit of 120 s was never near.
  Repeating: a second `workspace-flush` answered `flushed`, `seconds` 0, in 0.15 s; one with
  another key `workspace_refused`; the box protocol 410 `workspace-flushed`. With
  `timeoutSeconds` 5 under the same load: `workspace_flush_timeout` after 5.3 s, again after
  3.2 s with `timeoutSeconds` 3, and a third request with 120 answered `flushed` after 26.6 s
  with `seconds` 34.9 (the one write-out, counted from its start); nothing was lost. After a
  flush, `SIGTERM` found nothing mounted and `boxd-init` ended at once.
  Not measured: a flush longer than 35 s (so not whether `InvokeAgentRuntime` carries a
  request of 300 s), more than one writer, and a box that is short of memory.
- **Credentials over time.** Each box was read and written every 3 to 4 minutes.

  | Box | Result |
  | --- | --- |
  | This image; credentials of 15 minutes, `workspace-refresh` every 10 minutes (12 times) | Worked for the 2 h it was watched; the first access after a refresh took 0.2 to 0.3 s |
  | This image; credentials of 60 minutes, `workspace-refresh` every 40 minutes (3 times) | Worked for the 2 h it was watched |
  | An earlier build; credentials of 15 minutes, never replaced | Worked for the 3 h 20 min it was watched, 3 h of them after the credentials had expired: its connection was never made again |
  | An earlier build whose refresh replaced the file only; every 10 minutes | Worked for the 3 h 20 min it was watched |
  | A root test container, no watchdog; credentials of 15 minutes, never replaced | Failed for good after 76 minutes (the kernel log: `check lease failed … with error 13`) |
  | A root test container with the watchdog; the file replaced every 10 minutes, the certificate not | "Permission denied" 40 minutes after the proxy had been restarted; worked again 35 s after the certificate was removed and signed anew |
  | A root test container with the watchdog; expired credentials; the proxy killed | "Permission denied" from the restart on; worked again at the watchdog's next signing with new credentials |

  So an established mount can outlive its credentials for hours, and cannot be relied on to.
  A runtime update did not disturb the sessions that were running on the old version.
- **Cost of the two helpers**: the watchdog 29 MiB and 3 s of processor time in 29 minutes;
  no ended process stayed in the process table.

Not tested: a mount in a runtime with VPC network mode, a file system in another account or
region, an access point with another user than 1000, more than one hundred boxes on one access
point. The same through agentbox was tested separately (`docs/architecture.zh.md` §12, item 26).

A port preview that serves files with `python3 -m http.server`, as the examples do, needs Python
in the image: build with `--build-arg EXTRA_PACKAGES=python3`.
