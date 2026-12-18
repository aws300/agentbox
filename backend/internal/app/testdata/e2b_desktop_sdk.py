"""Drives a desktop box through the official E2B Desktop SDK (e2b-desktop).

Run by TestE2BDesktopSDK (e2b_sdk_test.go), which sets E2B_DOMAIN, E2B_API_KEY
(an agentbox access token) and SSL_CERT_FILE. It prints one JSON object per
step and exits 1 when a step fails. Steps marked "extra" are known not to work
on agentbox (docs/e2b-compat-evaluation.zh.md); they are reported and do not
fail the run. It needs an image with boxd 0.5.0 (images/desktop 0.1.8). The
check of the stream's key needs the openssl command with its legacy provider
(single DES, which VNC authentication uses).
"""

import base64
import json
import os
import socket
import ssl
import struct
import subprocess
import sys
import time
import traceback
import urllib.error
import urllib.request
from importlib.metadata import version

from e2b_desktop import Sandbox

# The port a desktop environment serves. E2B's default, 6080, is outside the
# range an AgentCore Runtime v2 can expose.
STREAM_PORT = int(os.environ.get("AGENTBOX_E2B_STREAM_PORT", "8081"))
failed = False


def step(name, fn, extra=False):
    global failed
    begin = time.time()
    try:
        detail = fn()
        print(json.dumps({"step": name, "ok": True, "seconds": round(time.time() - begin, 2), "detail": detail}), flush=True)
    except Exception as e:  # noqa: BLE001 - every failure is reported
        print(
            json.dumps(
                {
                    "step": name,
                    "ok": False,
                    "extra": extra,
                    "error": f"{type(e).__name__}: {e}"[:600],
                    "trace": traceback.format_exc()[-800:] if os.environ.get("AGENTBOX_E2B_TRACE") else "",
                }
            ),
            flush=True,
        )
        if not extra:
            failed = True


def check(cond, what):
    if not cond:
        raise AssertionError(what)


print(json.dumps({"sdk": "e2b-desktop (python)", "version": version("e2b-desktop"), "e2b": version("e2b")}), flush=True)

box = {}


def create():
    # The default template, "desktop". The SDK sets DISPLAY=:0 for the sandbox
    # and starts Xvfb (with this resolution) and the Xfce session itself, as
    # background commands it disconnects from; they run on.
    box["d"] = Sandbox.create(resolution=(1280, 800), dpi=96, timeout=600)
    return {"sandbox": "created"}


step("create (the desktop is up when create returns)", create)
if "d" not in box:
    sys.exit(1)
d = box["d"]


def screen_size():
    size = d.get_screen_size()
    check(tuple(size) == (1280, 800), f"screen size {size}")
    return list(size)


def clicks():
    d.move_mouse(400, 300)
    check(tuple(d.get_cursor_position()) == (400, 300), "move_mouse")
    d.left_click(640, 400)
    check(tuple(d.get_cursor_position()) == (640, 400), "left_click")
    d.right_click(700, 500)
    d.press("escape")
    d.middle_click(710, 510)
    d.double_click(720, 520)
    d.mouse_press("left")
    d.mouse_release("left")
    d.scroll("down", 2)
    d.scroll("up")
    d.drag((300, 300), (360, 340))
    check(tuple(d.get_cursor_position()) == (360, 340), "drag")
    return list(d.get_cursor_position())


def launch_and_windows():
    # The image's own command, on the desktop the SDK started.
    d.commands.run("sanddesk launch xfce4-terminal")
    d.wait(2500)
    windows = [w for w in d.get_application_windows("xfce4-terminal") if w]
    check(windows, "no terminal window")
    current = d.get_current_window_id()
    title = d.get_window_title(current)
    check("Terminal" in title, f"window title {title!r}")
    return {"windows": len(windows), "title": title}


def write_and_press():
    # Typed into the terminal, where `cat` writes it to a file that is read back.
    d.write("cat > /workspace/typed.txt")
    d.press("enter")
    d.write("Hello from agentbox 你好")
    d.press("enter")
    d.press(["ctrl", "d"])
    d.wait(500)
    typed = d.files.read("/workspace/typed.txt")
    check(typed == "Hello from agentbox 你好\n", f"typed {typed!r}")
    return typed.strip()


def open_folder():
    d.open("/workspace")
    d.wait(2500)
    check([w for w in d.get_application_windows("thunar") if w], "no file manager window")
    return "thunar"


def launch_editor():
    d.launch("org.xfce.mousepad")
    d.wait(2500)
    check([w for w in d.get_application_windows("mousepad") if w], "no editor window")
    return "mousepad"


def screenshot():
    data = d.screenshot()
    check(bytes(data[:8]) == b"\x89PNG\r\n\x1a\n", "not a PNG image")
    return {"bytes": len(data)}


def screenshot_in_workspace():
    # A screenshot written to the workspace.
    d.commands.run("scrot --pointer --overwrite /workspace/screen.png")
    data = d.files.read("/workspace/screen.png", format="bytes")
    check(bytes(data[:8]) == b"\x89PNG\r\n\x1a\n", "not a PNG image")
    return {"bytes": len(data)}


def page(url):
    # A program with the access token loads the page (a browser needs a ticket
    # from agentbox instead: CreateBoxTicket).
    req = urllib.request.Request(url, headers={"Authorization": "Bearer " + os.environ["E2B_API_KEY"]})
    with urllib.request.urlopen(req, timeout=30, context=ssl.create_default_context()) as res:
        body = res.read()
        check(res.status == 200 and b"noVNC" in body, f"stream page {res.status}")
        check(not res.headers.get("X-Frame-Options"), "the box set X-Frame-Options")
    return len(body)


def vnc_response(key, challenge):
    # VNC authentication: DES of the challenge, keyed with the first eight
    # characters of the key, the bits of each byte reversed.
    k = bytes(int(f"{b:08b}"[::-1], 2) for b in key.encode()[:8].ljust(8, b"\0"))
    out = subprocess.run(
        ["openssl", "enc", "-des-ecb", "-K", k.hex(), "-nopad", "-provider", "legacy", "-provider", "default"],
        input=challenge, capture_output=True, check=True,
    ).stdout
    check(len(out) == 16, "openssl did not encrypt the challenge")
    return out


def rfb(url, key=None):
    """Speaks VNC to the stream the way the page does: a WebSocket to
    /websockify on the port's host, with the access token. Returns the
    security types the server offers, whether the key was accepted, and the
    size and name of what is streamed."""
    host = url.split("/")[2]
    sock = ssl.create_default_context().wrap_socket(socket.create_connection((host, 443), timeout=30), server_hostname=host)
    sock.settimeout(20)
    nonce = base64.b64encode(os.urandom(16)).decode()
    sock.sendall(
        (
            f"GET /websockify HTTP/1.1\r\nHost: {host}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
            f"Sec-WebSocket-Key: {nonce}\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: binary\r\n"
            f"Authorization: Bearer {os.environ['E2B_API_KEY']}\r\n\r\n"
        ).encode()
    )
    raw = b""
    while b"\r\n\r\n" not in raw:
        chunk = sock.recv(4096)
        check(chunk, "the WebSocket handshake was cut")
        raw += chunk
    head, raw = raw.split(b"\r\n\r\n", 1)
    check(b" 101 " in head.split(b"\r\n")[0], f"WebSocket: {head.splitlines()[0]!r}")
    state = {"raw": raw, "data": b""}

    def more():
        chunk = sock.recv(65536)
        if not chunk:
            raise EOFError("the stream closed")
        state["raw"] += chunk

    def read(n):
        while len(state["data"]) < n:
            r = state["raw"]
            if len(r) < 2:
                more()
                continue
            size, off = r[1] & 0x7F, 2
            if size == 126:
                if len(r) < 4:
                    more()
                    continue
                size, off = struct.unpack(">H", r[2:4])[0], 4
            elif size == 127:
                if len(r) < 10:
                    more()
                    continue
                size, off = struct.unpack(">Q", r[2:10])[0], 10
            if len(r) < off + size:
                more()
                continue
            if r[0] & 0x0F == 8:
                raise EOFError("the stream closed")
            if r[0] & 0x0F in (0, 1, 2):
                state["data"] += r[off : off + size]
            state["raw"] = r[off + size :]
        out, state["data"] = state["data"][:n], state["data"][n:]
        return out

    def write(b):
        mask = os.urandom(4)
        sock.sendall(bytes([0x82, 0x80 | len(b)]) + mask + bytes(c ^ mask[i % 4] for i, c in enumerate(b)))

    out = {"types": [], "accepted": False}
    try:
        check(read(12) == b"RFB 003.008\n", "not a VNC server")
        write(b"RFB 003.008\n")
        n = read(1)[0]
        if n == 0:
            return out
        out["types"] = list(read(n))
        if 2 in out["types"]:
            if key is None:
                return out
            write(b"\x02")
            write(vnc_response(key, read(16)))
        elif 1 in out["types"]:
            write(b"\x01")
        else:
            return out
        if struct.unpack(">I", read(4))[0] != 0:
            return out
        out["accepted"] = True
        write(b"\x01")  # ClientInit: shared
        width, height = struct.unpack(">HH", read(4))
        read(16)
        name = read(struct.unpack(">I", read(4))[0])
        out.update(width=width, height=height, name=name.decode("utf-8", "replace"))
        return out
    except EOFError:
        return out
    finally:
        sock.close()


def stream():
    d.stream.start(port=STREAM_PORT)
    url = d.stream.get_url(view_only=True)
    check(f"{STREAM_PORT}-" in url and "/vnc.html" in url and "autoconnect=true" in url and "view_only=true" in url, "url shape")
    got = rfb(url)
    check(got["types"] == [1] and got["accepted"] and (got["width"], got["height"]) == (1280, 800), f"vnc {got}")
    return {"page_bytes": page(url), "port": STREAM_PORT, "vnc": got}


def stream_again():
    # stop() ends x11vnc; the SDK then looks for a process of that name before
    # it starts another. An ended x11vnc left in the process table (boxd
    # before 0.5.0 did not collect it) made this fail.
    d.stream.stop()
    d.stream.start(port=STREAM_PORT)
    got = rfb(d.stream.get_url())
    check(got["accepted"], f"vnc {got}")
    return {"page_bytes": page(d.stream.get_url())}


def stream_window():
    d.stream.stop()
    window = [w for w in d.get_application_windows("xfce4-terminal") if w][0]
    d.stream.start(port=STREAM_PORT, window_id=window)
    got = rfb(d.stream.get_url())
    check(got["accepted"] and 0 < got["width"] < 1280 and 0 < got["height"] < 800, f"not one window: {got}")
    return {"window": window, "vnc": got}


def stream_auth():
    d.stream.stop()
    d.stream.start(port=STREAM_PORT, require_auth=True)
    key = d.stream.get_auth_key()
    url = d.stream.get_url(auth_key=key)
    check(f"password={key}" in url, "the url does not carry the key")
    page(url)
    with_key, without, wrong = rfb(url, key), rfb(url), rfb(url, "wrong" + key)
    check(with_key["types"] == [2] and with_key["accepted"], f"with the key: {with_key}")
    check(without["types"] == [2] and not without["accepted"], f"without the key: {without}")
    check(not wrong["accepted"], f"with a wrong key: {wrong}")
    return {"with_key": with_key, "without_key": "refused", "wrong_key": "refused"}


def stream_default_port():
    # E2B's default port, 6080, is outside what a Runtime v2 exposes. The
    # SDK's start() succeeds (the proxy listens inside the box); the address
    # get_url() names cannot be reached. The image serves the same stream on
    # the environment's port as well.
    d.stream.stop()
    d.stream.start(port=6080)  # the default of a sandbox that has not named another port yet
    url = d.stream.get_url()
    check("6080-" in url, "url")
    req = urllib.request.Request(url, headers={"Authorization": "Bearer " + os.environ["E2B_API_KEY"]})
    try:
        with urllib.request.urlopen(req, timeout=30, context=ssl.create_default_context()) as res:
            status = res.status
    except urllib.error.HTTPError as e:
        status = e.code
    check(status != 200, "port 6080 answered: update the documents")
    served = page(url.replace("6080-", f"{STREAM_PORT}-", 1))
    return {"start": "ok", "url_6080_status": status, f"same_stream_on_{STREAM_PORT}": served}


def stream_stop():
    d.stream.stop()
    return "stopped"


def no_defunct():
    d.wait(1500)
    out = d.commands.run("ps -eo stat=,pid=,comm= | awk '$1 ~ /^Z/' | tr '\\n' ';'").stdout.strip()
    check(out == "", f"defunct processes: {out}")
    return "none"


def background_is_bounded():
    # A background command the SDK left is listed and can be killed; one with
    # a timeout ends at it.
    h = d.commands.run("sleep 300", background=True, timeout=0)
    h.disconnect()
    short = d.commands.run("sleep 300", background=True, timeout=3)
    short.disconnect()
    d.wait(1000)
    pids = [p.pid for p in d.commands.list()]
    check(h.pid in pids and short.pid in pids, f"not listed: {h.pid}, {short.pid} in {pids}")
    check(d.commands.kill(h.pid), "kill")
    d.wait(4000)
    pids = [p.pid for p in d.commands.list()]
    check(h.pid not in pids and short.pid not in pids, f"still listed: {pids}")
    return {"listed_after": len(pids)}


def exit_codes():
    # The daemon collects orphans; it must still report every command's own
    # exit status.
    for code in (0, 1, 7, 42, 130):
        try:
            got = d.commands.run(f"( ( sleep 0.1 ) & ) ; exit {code}").exit_code
        except Exception as e:  # noqa: BLE001 - CommandExitException carries the code
            got = getattr(e, "exit_code", None)
        check(got == code, f"exit {code} was reported as {got}")
    return "0, 1, 7, 42, 130"


def files_outside():
    # /tmp is read and remove only; everything else stays the workspace's.
    for call in (
        lambda: d.files.write("/tmp/agentbox-test.txt", "x"),
        lambda: d.files.read("/etc/passwd"),
        lambda: d.files.read("/tmp/../etc/passwd"),
        lambda: d.files.list("/tmp"),
    ):
        try:
            call()
        except Exception:  # noqa: BLE001 - refused, as it must be
            continue
        raise AssertionError("a file operation outside the workspace succeeded")
    return "refused"


step("get_screen_size", screen_size)
step("move_mouse, clicks, mouse_press/release, scroll, drag, get_cursor_position", clicks)
step("wait, get_application_windows, get_current_window_id, get_window_title", launch_and_windows)
step("write (non-ASCII), press, press a combination", write_and_press)
step("open() (a background command the SDK disconnects from)", open_folder)
step("launch() (a background command the SDK disconnects from)", launch_editor)
step("screenshot() (reads and removes a file in /tmp)", screenshot)
step("a background command is listed, killed, and ends at its timeout", background_is_bounded)
step("files outside the workspace: write, list and other directories refused", files_outside)
step("screenshot written to the workspace and read with files.read", screenshot_in_workspace)
step("command exit codes, with orphans left behind", exit_codes)
step(f"stream.start(port={STREAM_PORT}), get_url, the page with a Bearer token, VNC over the WebSocket", stream)
step("stream.stop, then stream.start again", stream_again)
step("stream.start(window_id): one window is streamed", stream_window)
step("stream.start(require_auth), get_auth_key: VNC accepts the key, refuses none and a wrong one", stream_auth)
step("stream.start() on E2B's default port 6080: starts, its address is unreachable", stream_default_port)
step("stream.stop", stream_stop)
step("no defunct process is left", no_defunct)
step("kill", lambda: d.kill())

sys.exit(1 if failed else 0)
