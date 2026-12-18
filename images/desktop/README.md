# agentbox desktop environment

A custom agentbox environment on **Amazon Bedrock AgentCore Runtime v2**: the
[agentbox base image](../base/README.md) plus a graphical Linux desktop, built the way
[E2B Desktop](https://github.com/e2b-dev/desktop) is built. A box of this environment has a
screen that a program can drive (click, type, take a screenshot) and that a person can watch and
use in a browser through one box port.

| | |
| --- | --- |
| Stack | Xvfb, an Xfce session, x11vnc, E2B's fork of noVNC with websockify, xdotool, scrot: E2B Desktop's |
| Control | The `sanddesk` command, run through the box's ordinary command execution. Its commands are the methods of E2B's Desktop SDK |
| Programs | A terminal (`xfce4-terminal`), a text editor (`org.xfce.mousepad`), a file manager (`thunar`), Firefox ESR (`firefox-esr`) |
| Stream | noVNC on port 8081: `/vnc.html?autoconnect=true&resize=scale[&view_only=true][&password=<authKey>]` |
| Image size | 387 MB compressed in Amazon ECR (base image: 110 MB; both about 30 MB more than before amazon-efs-utils). Without Firefox about 80 MB less |
| Runs as | The non-root user `box`; files live in `/workspace`. No init system: the image starts as root for the base image's `boxd-init` alone, which starts boxd as `box` |
| Workspace | Local to the box, or one Amazon EFS access point mounted at `/workspace` when the box is created with one ([base image, "A mounted workspace"](../base/README.md#a-mounted-workspace)). The desktop's own state is outside it either way: `~/.sanddesk`, `~/.config`, `/tmp/sanddesk` |
| File API | `/workspace`, and under `/tmp` reading and removing a regular file (`BOXD_EXTRA_FILE_ROOTS=/tmp`) |
| Idle cost | Nothing runs until `sanddesk start`. Running: about 125 MiB and under 0.1 % of one core, with or without a viewer on a still screen |

## The `sanddesk` command

Every command prints exactly one JSON object on stdout and exits 0. On failure it exits non-zero
and prints `{"error":"…"}`. (`--help` prints usage instead.) What it starts outlives the command
and logs under `/tmp/sanddesk/`. Its records and the stream's key are in `~/.sanddesk/`, which
the file API does not reach.

| Command | Does | Prints |
| --- | --- | --- |
| `start [--resolution 1280x800] [--dpi 96]` | Xvfb on display `:0` and the Xfce session; each only if it is not running. A different resolution while it runs is an error: `stop` first | `{"display":":0","width":1280,"height":800,"running":true}` |
| `status` | Nothing | The same, with `"running"`, `"xfce"` and `"stream":{…}` |
| `stop` | Stops the stream and the desktop, and what was started on it | `{"running":false}` |
| `stream start [--window-id ID] [--require-auth]` | Starts the desktop if needed, then x11vnc (`-forever -shared -wait 50 -rfbport 5900`, loopback only; `-nopw`, or a key with `--require-auth`; `-id` for one window) and noVNC's proxy on port 8081. Called again with the same options it prints the same; with other options it is an error | `{"port":8081,"path":"/vnc.html"}`, with `"authKey":"…"` under `--require-auth` |
| `stream stop`, `stream status` | | `{"running":false}`; `{"port":8081,"path":"/vnc.html","running":true,"requireAuth":false}` |
| `screenshot [--out FILE.png]` | The screen with the pointer (`scrot --pointer`). A relative `FILE` is relative to the current directory; default `/workspace/screenshot.png` | `{"path":"FILE.png","bytes":N,"width":W,"height":H}` |
| `left-click [X Y]`, `right-click`, `middle-click`, `double-click` | Moves to X Y when given, then clicks | `{"x":X,"y":Y}` |
| `move-mouse X Y` | | `{"x":X,"y":Y}` |
| `mouse-press [left\|right\|middle]`, `mouse-release […]` | Holds, releases a button | `{"button":"left"}` |
| `scroll up\|down [AMOUNT]` | Wheel clicks | `{"direction":"down","amount":1}` |
| `drag X1 Y1 X2 Y2` | Press at the first point, release at the second | `{"from":{…},"to":{…}}` |
| `write [--chunk-size 25] [--delay 75] TEXT` | Types TEXT, any Unicode, in chunks (`xdotool type`). A character the keyboard map lacks gets a key of its own first, so none is lost | `{"characters":N}` |
| `press KEY [KEY…]` | One key, or several as one combination: `press ctrl c`, `press ctrl+c`. E2B's names (`enter`, `esc`, `ctrl`, `alt`, `shift`, `super`, `tab`, `f1`…) or X keysyms | `{"key":"Control_L+c"}` |
| `get-screen-size`, `get-cursor-position` | | `{"width":W,"height":H}`, `{"x":X,"y":Y}` |
| `get-current-window-id`, `get-application-windows APP`, `get-window-title ID` | APP is a window class, for example `mousepad` | `{"windowId":"…"}`, `{"windows":["…"]}`, `{"title":"…"}` |
| `launch APP [URI]` | Starts an application. APP is a desktop id (`org.xfce.mousepad`), the last part of one or the program of its entry (`mousepad`), or a program on the `PATH`. An unknown name is an error that lists the installed ids | `{"application":"…","pid":N}` |
| `open PATH-OR-URL` | Opens it with its default application (`xdg-open`) | `{"target":"…","pid":N}` |
| `wait MS` | Sleeps | `{"waited":MS}` |

- **Arguments that are data are never read as options.** The text of `write`, the keys of
  `press`, the arguments of `launch` and `open` may start with `-` (`sanddesk write '-x'`), and an
  explicit `--` before them is accepted (`sanddesk write -- '-x'`). Pass each value as one quoted
  shell word.
- **`DISPLAY` is not set** for ordinary commands, so they stay headless. A program that should
  appear on the desktop is started with `sanddesk launch`, or with `DISPLAY=:0` in a session of its
  own, because a command's processes end with the command:
  `DISPLAY=:0 setsid -f xfce4-terminal >/tmp/term.log 2>&1 </dev/null`.
- **Coordinates** are screen pixels from the top left corner.
- The action commands need the desktop: without it they answer
  `{"error":"the desktop is not running; run `sanddesk start` first"}`.
- A desktop that was started without `sanddesk` (the E2B Desktop SDK starts `Xvfb :0` and
  `startxfce4` itself) is the same desktop: `sanddesk` finds it, reports its size, and `stop`
  stops it.

### The stream

`stream start` serves the noVNC page and its WebSocket on `0.0.0.0:8081`. Through agentbox that is
the box's port 8081 on the sandbox domain. The page loads everything with relative addresses and
derives the WebSocket address from its own, so it works under any host name behind a proxy that
passes HTTP and WebSocket. The box sets no `X-Frame-Options` and no `Content-Security-Policy`:
whether the page may be framed is agentbox's decision (`server.sandbox_frame_ancestors`).

```
https://8081-<box id>.<sandbox domain>/vnc.html?autoconnect=true&resize=scale&view_only=true
```

| Parameter | Meaning |
| --- | --- |
| `autoconnect=true` | Connect at once |
| `resize=scale` | Fit the screen to the window (`off`, `remote`) |
| `view_only=true` | The page sends no input. This is a setting of the page, not a permission: leave it out and the same address controls the desktop |
| `password=<authKey>` | The key of `stream start --require-auth` |

Who may open the port is decided by agentbox (`box:port`), on every request. A program sends its
access token (`Authorization: Bearer`); a browser cannot, so a signed-in person gets a one-time
ticket from `CreateBoxTicket` (purpose `BOX_TICKET_PURPOSE_PORT`, port 8081) and opens the address
it returns with the path and parameters above. That address is a bearer capability: it goes to the
person only, never into a tool result or any other text a model reads.

## How it maps to E2B Desktop

| E2B Desktop | Here |
| --- | --- |
| Template `desktop` (Ubuntu 22.04) | This image (Debian 13 on the agentbox base image) |
| `Sandbox.create(resolution, dpi)`: the SDK runs `Xvfb :0 -ac -screen 0 WxHx24 -retro -dpi N -nolisten tcp -nolisten unix`, then `startxfce4` | `sanddesk start`: the same two commands, each in a session of its own. Default 1280x800 (E2B: 1024x768) |
| `stream.start(windowId, requireAuth)`: `x11vnc -bg -display :0 -forever -wait 50 -shared -rfbport 5900 -nopw\|-usepw [-id W]`, `novnc_proxy --vnc localhost:5900 --listen 6080 --web /opt/noVNC` | `sanddesk stream start`: the same, with `-localhost -norc -desktop Desktop`, the key in `~/.sanddesk/vncpasswd` (`-rfbauth`), port 8081, `--file-only --heartbeat 30` |
| `stream.getUrl(autoConnect, viewOnly, resize, authKey)` | The same parameters; the host is the box port's |
| `screenshot()`, `leftClick`…`launch`, `open`, `wait` | The commands of the same names in kebab-case, running the same `xdotool`, `scrot`, `xrandr`, `gtk-launch`, `xdg-open` command lines |
| `write`: chunks of 25 UTF-16 units | Chunks of 25 characters, so a chunk never ends inside a character |
| The key names of `press` | The SDK's table, unchanged |
| noVNC: `e2b-dev/noVNC`, branch `e2b-desktop` (no control bar, no logo), websockify v0.12.0, in `/opt/noVNC` | The same, pinned to commits. The page's title is "Desktop" and E2B's icons are removed |

Left out of E2B's package list, because the examples do not need them: xfce4-goodies,
LibreOffice, Chrome, VS Code, xpaint, xpdf, galculator, tint2, x11-apps, xserver-xorg, ffmpeg,
numpy, netcat, sudo. Instead of gedit and pcmanfm the image has Xfce's own editor and file
manager. Added: a system font for Chinese, Japanese and Korean. Changed in the session: no
compositing (the screen is drawn by the CPU), one workspace, a flat backdrop, no SSH or GnuPG
agent.

### With the E2B Desktop SDK

The official SDK (`e2b-desktop` for Python, `@e2b/desktop` for JavaScript) works against this
image through agentbox's E2B entrance (`../../docs/e2b-subset.md`), with the environment mapped to
the template `desktop` in `e2b.templates`. The SDK calls no API of its own: it runs the commands
above in the sandbox, some of them in the background, and disconnects from those at once. It
needs three things of boxd (`../base/README.md`; the first two since 0.4.0, the third since 0.5.0):

| The SDK does | What makes it work |
| --- | --- |
| Starts `Xvfb :0 -screen 0 WxHx24 -dpi N …`, `startxfce4`, `gtk-launch` (`launch()`), `xdg-open` (`open()`) and noVNC's proxy as background commands and disconnects | A command started through the E2B entrance runs on when its caller disconnects (`X-Boxd-Detach`). The image runs the real programs; `resolution` reaches Xvfb |
| `screenshot()`: `scrot` into `/tmp`, `files.read`, `files.remove` | The image sets `BOXD_EXTRA_FILE_ROOTS=/tmp`: a regular file under `/tmp` can be read and removed through the file API |
| `stream.stop()` ends x11vnc with `pkill`; `stream.start()` first looks for a process named x11vnc | boxd collects ended processes, so an x11vnc that was stopped is gone from the process table and the stream can be started again |

Two commands of the image's own remain in front of the real ones:

| Command | Why it is still there |
| --- | --- |
| `/usr/local/bin/xdotool` | `write()` runs `xdotool type`. Before it, the text's non-ASCII characters get keys of their own (`sanddesk premap`); without that the last character was sometimes lost. Not related to boxd |
| `/opt/noVNC/utils/novnc_proxy` | Starts noVNC's launcher (`novnc_proxy.real`) on the port asked for **and** on 8081, because E2B's default port cannot be exposed (below). The JavaScript SDK always asks for 6080, whatever `port` it was given, and then waits for the port it was given: without this it could not start a stream on 8081. The proxies are its children: `stream.stop()` ends them |

Removed in 0.1.7, because boxd 0.4.0 made them unnecessary: the stand-ins for `Xvfb`,
`startxfce4`, `xdpyinfo`, `gtk-launch` and `xdg-open`, and the variables `SANDDESK_RESOLUTION`
and `SANDDESK_DPI`. `net-tools` stays installed (the SDK waits for the port with `netstat`), and
the image sets `LANG=C.UTF-8` (without a UTF-8 locale `xdotool type` rejects non-ASCII text).

`sanddesk stream start` uses an x11vnc the SDK started instead of starting a second one, and
`sanddesk stream stop` leaves the SDK's x11vnc alone. A proxy the SDK started is replaced by
`sanddesk`'s own on 8081.

What is different from E2B (`../../docs/e2b-compat-evaluation.zh.md` §8.2 has every method):

- **The default stream port, 6080**: an AgentCore Runtime v2 exposes ports 8000 to 12000 only.
  `stream.start()` without a port succeeds, and the address `get_url()` then names cannot be
  reached (agentbox answers 404: the environment does not declare the port). The same stream is on
  8081. Call `stream.start(port=8081)`; `get_url()` then names the served port.
- **`stream.start(require_auth=True)`** works: VNC accepts `get_auth_key()` and refuses a
  connection without it or with another. In the Python SDK a later `stream.start()` without
  `require_auth` in the same sandbox keeps asking for a key, and that key is the word `None`
  (the SDK's own behaviour); in the JavaScript SDK it makes a new key.
- **`dpi`** reaches Xvfb, and the Xfce session then sets 96 again, with or without the SDK.
- **`launch()`** takes a desktop id (`org.xfce.mousepad`), as on E2B: it is `gtk-launch`.
  `sanddesk launch` also takes a program name.
- **Files under `/tmp`** can be read and removed, not written or listed: `files.write("/tmp/…")`
  is refused. Write to `/workspace`.
- A background command's output after the SDK disconnected is lost; `commands.connect` is not
  implemented.
- A browser cannot open `get_url()` by itself: agentbox authenticates every request to a port, so
  it needs a ticket (above). A program with the access token can.

What `/tmp` holds in a box of this image, and so what `box:files` can read and remove there:
screenshots, `sanddesk`'s logs (`/tmp/sanddesk/*.log`), the SDK's `x11vnc_stderr.log` and
`novnc.log`, the X server's lock file, a file of the Xfce session manager (`.xfsm-ICE-*`), and
whatever the box's programs and commands leave there. Not the stream's key, and no socket.

## Licences

| Component | Licence | In the image |
| --- | --- | --- |
| E2B Desktop template (`e2b-dev/desktop`): the package list, `files/xfce4-desktop.xml`, `files/noblank.desktop`, `files/firefox-policies.json` are adapted from it | Apache-2.0 | `/usr/local/share/sanddesk/licenses/E2B-desktop.LICENSE` |
| E2B Desktop SDK (`e2b-dev/E2B`, `packages/desktop-js`, `desktop-python`): `sanddesk`'s command lines, key table and stream parameters are adapted from it | MIT, Copyright (c) 2025 FOUNDRYLABS, INC. | `/usr/local/share/sanddesk/licenses/E2B-desktop-sdk.LICENSE` |
| noVNC 1.7.0, E2B's fork at `af7c2d17` | MPL-2.0 (core), BSD-2-Clause (HTML, CSS), OFL-1.1 (fonts), CC BY-SA 3.0 (images) | `/opt/noVNC/LICENSE.txt`, `/opt/noVNC/docs/LICENSE.*`, `/opt/noVNC/SOURCE` |
| websockify v0.12.0 at `99f83ca0` | LGPL-3.0 | `/opt/noVNC/utils/websockify/COPYING` |
| x11vnc | GPL-2.0-or-later, with an OpenSSL exception | `/usr/share/doc/x11vnc/copyright` |
| Xfce (session, xfwm4, xfdesktop, panel, settings, terminal, Mousepad, Thunar) | GPL-2.0-or-later; libraries LGPL-2.0-or-later | `/usr/share/doc/<package>/copyright` |
| Xvfb (X.Org), xdotool, scrot | MIT/X11, BSD-3-Clause, MIT-feh | `/usr/share/doc/<package>/copyright` |
| Firefox ESR, WenQuanYi Micro Hei | MPL-2.0; Apache-2.0 or GPL-3.0 with a font exception | `/usr/share/doc/<package>/copyright` |

The Debian packages are installed unmodified; the licence files of the packages installed by this
Dockerfile are kept (the base image removes `/usr/share/doc`). E2B's name and icons are not used:
they are E2B's marks. This directory is Apache-2.0 like the rest of the repository; `licenses/`
holds the two E2B licence texts and says what was adapted.

## Build and push

Build the base image first (`../base`), then this one on top of it, for the CPU architecture of
the runtime (ARM64 unless the runtime is created with x86-64).

```bash
REGION=us-west-2
ACCOUNT=$(aws sts get-caller-identity --query Account --output text)
ECR=$ACCOUNT.dkr.ecr.$REGION.amazonaws.com

aws ecr create-repository --region "$REGION" --repository-name agentbox/desktop
aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$ECR"

docker buildx build --platform linux/arm64 --provenance=false \
  --build-arg BASE_IMAGE="$ECR/agentbox/base:0.7.0" \
  -t "$ECR/agentbox/desktop:0.2.0" --push .
```

| Build argument | Default | |
| --- | --- | --- |
| `WITH_BROWSER` | `true` | `false` leaves Firefox ESR out |
| `CJK_FONT_PACKAGE` | `fonts-wqy-microhei` | `fonts-noto-cjk` is the fuller font, about 60 MB more |
| `NOVNC_COMMIT`, `WEBSOCKIFY_COMMIT` | pinned | The build fails if the fetched commit is another one |

`make smoke` runs the image locally, as the user `box`: it starts the stream, types into the
editor, takes a screenshot and stops.

The Dockerfile ends with `USER root`, as every image on the base image must: `boxd-init` is
process 1 and runs boxd, and with it the whole desktop, as `box`. Nothing of the desktop is
root.

## Create the runtime

As for [the base image](../base/README.md#create-the-runtime-v2), with the warm-up hook: a session
starts from a snapshot whose files are slow on their first read, and the image sets
`BOXD_WARMUP_COMMAND=sanddesk-warmup`, which starts and stops the desktop once while the runtime
is prepared. The same hook runs the programs of a workspace mount once. Both together took 24 s
of the hook's 120 s.

```bash
cat > runtime.json <<JSON
{
  "agentRuntimeName": "agentbox_desktop",
  "agentRuntimeArtifact": {
    "containerConfiguration": { "containerUri": "$ECR/agentbox/desktop:0.2.0" }
  },
  "roleArn": "arn:aws:iam::$ACCOUNT:role/agentbox-runtime-execution",
  "platformVersion": "V2",
  "networkConfiguration": { "networkMode": "PUBLIC" },
  "protocolConfiguration": { "serverProtocol": "HTTP" },
  "allowedPorts": [ { "port": 8000 }, { "port": 8081 } ],
  "lifecycleConfiguration": { "idleRuntimeSessionTimeout": 900, "maxLifetime": 28800 },
  "hooksConfiguration": { "build": { "warmup": { "action": { "httpPost": { "path": "/warmup" } } } } },
  "tags": { "Project": "agentbox" }
}
JSON

aws bedrock-agentcore-control create-agent-runtime --region "$REGION" --cli-input-json file://runtime.json
```

`allowedPorts` 8000 is boxd and 8081 the stream. Without `resourceConfigurations` a box has
2 vCPU and 8 GB and is billed by use, which suits a desktop that mostly waits. To change the
image or a setting later, call `update-agent-runtime` with the whole configuration again,
`hooksConfiguration` included. If the deployment limits its roles to named runtimes
(`RuntimeArns` of the CloudFormation stack), add the new runtime's ARN there.

## Register the environment in agentbox

```yaml
environments:
  - name: desktop
    backend: runtime
    version: "1"
    description: Linux desktop (Xfce) driven with the sanddesk command. Files in /workspace.
    runtime:
      arn: arn:aws:bedrock-agentcore:us-west-2:111122223333:runtime/agentbox_desktop-abcdefghij
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000, 8081]
      ports: [8081]              # the stream, reachable through the sandbox domain
      workdir: /workspace
      desktop: true              # offer the desktop_* MCP tools for boxes of this environment
    max_session_ttl: 8h
    default_idle_timeout: 15m

e2b:
  templates: {desktop: desktop}  # only for the E2B Desktop SDK
```

```cedar
// Everyone whose token has box:use may drive a desktop.
@id("desktop-box")
permit (
  principal,
  action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
  resource == Environment::"desktop"
);

// Opening the stream, for people only.
@id("desktop-stream")
permit (principal, action == Action::"box:port", resource == Environment::"desktop")
when { principal.kind == "user" };
```

## Use it through agentbox

```bash
BOX=$(curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"environment":"desktop"}' https://agentbox.example.com/v1/boxes | jq -r .box.boxId)
run() { curl -sS -N -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "$(jq -nc --arg c "$1" '{command:$c}')" "https://agentbox.example.com/v1/boxes/$BOX:executeCommand"; }

run 'sanddesk stream start'                       # the desktop and its stream
run 'sanddesk launch org.xfce.mousepad && sanddesk wait 2000'
run "sanddesk write 'Hello from agentbox 你好' && sanddesk press ctrl a"
run 'sanddesk screenshot --out desktop.png'

curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"paths":["desktop.png"]}' "https://agentbox.example.com/v1/boxes/$BOX/files:read" \
  | jq -r '.files[0].data' | base64 -d > desktop.png

# For the signed-in person: a one-time address of the stream (do not log it).
curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"purpose":"BOX_TICKET_PURPOSE_PORT","port":8081}' \
  "https://agentbox.example.com/v1/boxes/$BOX:ticket" | jq -r .url
# open <that address, with the path /vnc.html and &autoconnect=true&resize=scale&view_only=true>

curl -sS -X POST -H "Authorization: Bearer $TOKEN" -d '{}' "https://agentbox.example.com/v1/boxes/$BOX:stop"
```

Over MCP the same steps are `box_create`, `box_execute_command` and `box_read_files`, or, where
the environment is marked `runtime.desktop: true`, the `desktop_*` tools (`../../docs/usage.md`,
"Desktop tools"): they run `sanddesk` in the caller's box and return the screenshot as an image.
The ticket has no MCP tool.

## Limits

- No GPU and no sound. The screen is drawn by the CPU; video and 3D programs are slow.
- VNC over a WebSocket: fine for watching and for occasional use by hand, not for smooth video.
  A VNC key is at most 8 characters long in effect (the protocol's limit).
- `view_only=true` is the page's setting. Who may reach the port at all is agentbox's policy.
- The warm-up leaves the desktop stopped: the first `sanddesk start` of a box takes about 3 s.
- A box lives at most 8 hours and loses its files when it ends, unless it was created with a
  mounted workspace: then what is in `/workspace` is in the file system.

## What was measured

Locally (Docker, ARM64, 2026-12-17): `sanddesk start` 0.6 to 0.7 s, `stream start` 0.2 s more,
through boxd's process API as agentbox calls it; every command of the table once; `write` of
`Hello from agentbox 你好，世界 – café` into a terminal running `cat`, the file compared byte for
byte; the stream page in headless Chromium through an nginx reverse proxy under another host
name, where `view_only=true` blocked a click and typed keys and the same page without it
delivered them; a wrong or missing `password` did not connect.

On AgentCore Runtime v2 (us-west-2, ARM64, 2026-12-17), through a deployed agentbox: creating a
box 1.7 to 1.9 s; the first `sanddesk stream start` 3.2 s; launching the terminal, typing
`-x Hello from agentbox 你好`, a key combination and the screen size 3.6 s; a screenshot 0.2 to
0.5 s, read back as a 1280x800 PNG; the stream page and its WebSocket (`RFB 003.008`) on the box
port with a token, 401 without; the `desktop_*` MCP tools, with text made to look like shell
(`$(id)`, quotes, a leading `-`) typed as written. With the E2B Desktop SDK (Python,
`e2b-desktop` 2.7.3): see the compatibility document.

Image 0.1.7 (boxd 0.4.0), the same day. Locally through boxd's process API with `X-Boxd-Detach`:
the SDK's own command lines for Xvfb (1440x900), `startxfce4`, `gtk-launch`, `xdg-open`, the
screenshot in `/tmp` read and removed, the stream on 6080 and 8081 and its end by a signal;
`sanddesk` on that desktop, and `sanddesk stop`, which left nothing running. On AgentCore
(runtime version 7): the E2B Desktop SDK run four times (compatibility document §8.2); through
the deployed agentbox, all twelve `desktop_*` MCP tools, each checked by its effect (the window
of a launched or opened program, the pointer position after a move and a drag, typed text read
back from a file, a 1280x800 PNG), `desktop_launch` with `mousepad` and with an unknown name,
`sanddesk` start, stream, launch, press, screenshot and stop, the stream page and its WebSocket.

Image 0.1.8 (boxd 0.5.0), the same day, on AgentCore (runtime version 8): the E2B Desktop SDKs
for Python (`e2b-desktop` 2.7.3) and JavaScript (`@e2b/desktop` 2.5.1), twenty steps each, four
runs each, all passed: among them a stream stopped and started again, a stream of one window
(VNC reported 817x483), a stream with a key (VNC accepted the key and refused none and a wrong
one), and no defunct process at the end. Through the deployed agentbox again: the twelve
`desktop_*` MCP tools, the `sanddesk` commands each on its own (`start`, `stream start` →
`{"port":8081,"path":"/vnc.html"}`, `launch mousepad`, `write`, `screenshot --out`,
`get-screen-size`), the stream stopped and started again, and no defunct process after `stop`.

Image 0.2.0 (boxd 0.6.0 under `boxd-init`, amazon-efs-utils 4.0.1), 2026-12-18, on AgentCore,
on a runtime of its own (`agentbox_desktop_mnt`; not the deployed environment):

- **The end of a mounted box** (image `0.2.0-mnt.9`, boxd 0.7.0): a writer at full speed without
  `fsync`, `workspace-flush` after 10 s, then the stop: 2,108,686,336 bytes handed to the kernel,
  2,108,686,336 in the file system, the flush took 35.0 s. See
  [`../base`](../base/README.md), "A mounted workspace".
- **With an access point mounted at `/workspace`** (the initialisation sent by hand, as agentbox
  sends it for a box created with a workspace grant): `sanddesk stream start`, `launch org.xfce.mousepad
  /workspace/editor-note.txt`, `write`, `press ctrl s`, `screenshot --out
  /workspace/desktop-shot.png`, `get-screen-size`, `status`: 8.3 s together. The saved file and
  the screenshot were read from another client of the same file system (a pod that mounts it)
  at once, owned by 1000:1000. Every process of the desktop ran as `box`; root were
  `boxd-init`, `efs-proxy` and the mount watchdog.
  The initialisation with the mount: a median of 3.6 s over 12 new sessions, 8 to 9 s for the
  first two after a new runtime version (1.6 s without a mount).
- **Without a mount, through an agentbox server** started for the test: all twelve `desktop_*`
  MCP tools, each checked by its effect (`TestLiveDesktopMCP`: the pointer after a move, a click
  and a drag, a command typed into a terminal and run, the window of an opened file, a 1280x800
  PNG, no defunct process after `sanddesk stop`), `TestLiveDesktop`, and the E2B Desktop SDKs for
  Python and JavaScript, twenty steps each, all passed. Creating a box 1.9 to 2.0 s.

Not measured: x86-64, a stream held longer than a few minutes, the address after a ticket in a
real browser, the SDKs through a deployed agentbox (the deployment has no E2B entrance), the
32-process limit and a detached command's deadline beyond a few seconds on AgentCore (unit tests
only).
