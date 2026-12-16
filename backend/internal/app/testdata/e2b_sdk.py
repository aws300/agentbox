"""Drives agentbox through the official E2B Python SDK.

Run by TestE2BSDK (e2b_sdk_test.go), which sets E2B_DOMAIN, E2B_API_KEY (an
agentbox access token) and SSL_CERT_FILE. It prints one JSON object per step
and exits 1 when a step of the declared subset fails. Steps marked "extra"
are reported and do not fail the run.
"""

import json
import os
import sys
import traceback

import e2b
from e2b import CommandExitException, Sandbox

TEMPLATE = os.environ.get("AGENTBOX_E2B_TEMPLATE", "base")
failed = False


def step(name, fn, extra=False):
    global failed
    try:
        detail = fn()
        print(json.dumps({"step": name, "ok": True, "detail": detail}), flush=True)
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


from importlib.metadata import version

print(json.dumps({"sdk": "e2b (python)", "version": version("e2b")}), flush=True)

# An image whose daemon is older than boxd 0.3.0 cannot take environment
# variables: create without any, and check that asking for some is refused.
NO_ENVS = os.environ.get("AGENTBOX_E2B_NO_ENVS") == "1"

sbx = None


def create():
    global sbx
    sbx = Sandbox.create(
        TEMPLATE,
        timeout=120,
        envs=None if NO_ENVS else {"GREETING": "hello", "EMPTY": ""},
        metadata={"suite": "agentbox"},
    )
    return sbx.sandbox_id


step("create", create)
if sbx is None:
    sys.exit(1)


def run():
    r = sbx.commands.run('echo "$GREETING from the box"; echo err >&2', envs={"GREETING": "hello"} if NO_ENVS else None)
    check(r.exit_code == 0, r)
    check(r.stdout == "hello from the box\n", repr(r.stdout))
    check(r.stderr == "err\n", repr(r.stderr))
    return r.stdout.strip()


def run_exit_code():
    try:
        sbx.commands.run("exit 7")
    except CommandExitException as e:
        check(e.exit_code == 7, e.exit_code)
        return 7
    raise AssertionError("no CommandExitException")


def run_streaming():
    out = []
    r = sbx.commands.run(
        "for i in 1 2 3; do echo $i; sleep 0.2; done", on_stdout=out.append, envs={"X": "1"}
    )
    check("".join(out) == "1\n2\n3\n" and r.exit_code == 0, out)
    return len(out)


def files_write_read():
    info = sbx.files.write("hello.txt", "héllo wörld")
    check(info.name == "hello.txt", info)
    check(sbx.files.read("hello.txt") == "héllo wörld", "text")
    blob = bytes(range(256)) * 64
    sbx.files.write("dir/sub/b.bin", blob)
    check(bytes(sbx.files.read("dir/sub/b.bin", format="bytes")) == blob, "bytes")
    return info.path


def files_list():
    names = sorted(e.name for e in sbx.files.list("."))
    check("hello.txt" in names and "dir" in names, names)
    return names


def files_remove():
    check(sbx.files.exists("hello.txt"), "exists before")
    sbx.files.remove("hello.txt")
    check(not sbx.files.exists("hello.txt"), "exists after")
    sbx.files.remove("dir")
    return "removed"


def files_seen_by_commands():
    sbx.files.write("from-sdk.txt", "x")
    r = sbx.commands.run("cat from-sdk.txt && pwd")
    check(r.stdout.startswith("x"), r.stdout)
    return r.stdout[1:].strip()


step("commands.run", run)
step("commands.run exit code", run_exit_code)
step("commands.run streaming", run_streaming)
step("files.write/read", files_write_read)
step("files.list", files_list)
step("files.remove", files_remove)
step("files and commands share the workspace", files_seen_by_commands)


def set_timeout():
    sbx.set_timeout(300)
    info = sbx.get_info()
    return str(info.end_at)


def is_running():
    check(sbx.is_running() is True, "is_running")
    return True


def listed():
    ids = [s.sandbox_id for s in Sandbox.list().next_items()]
    check(sbx.sandbox_id in ids, ids)
    return len(ids)


def connect():
    other = Sandbox.connect(sbx.sandbox_id)
    r = other.commands.run("echo again")
    check(r.stdout == "again\n", r.stdout)
    return other.sandbox_id == sbx.sandbox_id


step("set_timeout / get_info", set_timeout)
step("is_running", is_running)
step("Sandbox.list", listed)
step("Sandbox.connect", connect)


def background_and_kill():
    h = sbx.commands.run("sleep 60", background=True)
    pids = [p.pid for p in sbx.commands.list()]
    check(h.pid in pids, pids)
    check(sbx.commands.kill(h.pid) is True, "kill")
    return h.pid


def stdin():
    h = sbx.commands.run("head -n 1", background=True, stdin=True)
    sbx.commands.send_stdin(h.pid, "typed\n")
    r = h.wait()
    check(r.stdout == "typed\n", r.stdout)
    return r.stdout.strip()


def pty():
    out = []
    h = sbx.pty.create(e2b.PtySize(rows=24, cols=80))
    sbx.pty.send_stdin(h.pid, b"echo pt''y-ok; exit\n")
    h.wait(on_pty=lambda b: out.append(bytes(b)))
    check(b"pty-ok" in b"".join(out), out)
    return "pty-ok"


def outside_workspace():
    try:
        sbx.files.write("/etc/agentbox-test", "x")
    except Exception as e:  # noqa: BLE001
        return type(e).__name__
    raise AssertionError("a write outside the workspace succeeded")


def signed_url():
    try:
        url = sbx.download_url("from-sdk.txt")
    except Exception as e:  # noqa: BLE001
        return "refused by the SDK: " + type(e).__name__
    import httpx

    code = httpx.get(url, verify=os.environ.get("SSL_CERT_FILE", True)).status_code
    check(code in (401, 501), code)
    return code


def envs_refused():
    try:
        Sandbox.create(TEMPLATE, timeout=60, envs={"A": "1"}).kill()
    except Exception as e:  # noqa: BLE001
        return f"{type(e).__name__}: {e}"[:200]
    raise AssertionError("a creation with envs succeeded on an image that cannot set them")


if NO_ENVS:
    step("create with envs is refused by an old image", envs_refused, extra=True)

step("commands background/list/kill", background_and_kill, extra=True)
step("commands stdin", stdin, extra=True)
step("pty", pty, extra=True)
step("files outside the workspace are refused", outside_workspace, extra=True)
step("signed file URL is refused", signed_url, extra=True)


def kill():
    check(sbx.kill() is True, "kill")
    check(sbx.is_running() is False, "is_running after kill")
    return "killed"


step("kill", kill)

sys.exit(1 if failed else 0)
