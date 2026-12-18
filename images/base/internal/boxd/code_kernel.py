# The Python session of a box: one long-lived interpreter that runs the cells boxd sends it and
# keeps what they define. boxd starts it with `python3 -u -c <this file>`.
#
# Requests arrive on file descriptor 3, one JSON object per line: {"nonce": "...", "code": "..."}.
# A cell's output goes straight to the standard output and error of this process, so that what
# its subprocesses and C extensions print is in it too. After a cell, the end mark is written to
# both streams; the one on standard output carries the exit status. Standard input is /dev/null.
import ast
import json
import linecache
import os
import signal
import sys
import traceback

_MARK = "\x00boxd-cell-end:"


def _run(code, name, ns):
    """Run one cell. Returns its exit status: 0, or what sys.exit named, or 1 for an exception."""
    try:
        # Only a running cell can be interrupted.
        signal.signal(signal.SIGINT, signal.default_int_handler)
        linecache.cache[name] = (len(code), None, code.splitlines(True), name)
        tree = ast.parse(code, name, "exec")
        last = None
        if tree.body and isinstance(tree.body[-1], ast.Expr):
            # Like an interactive interpreter: the value of a last expression is shown.
            last = ast.Expression(tree.body.pop().value)
        exec(compile(tree, name, "exec"), ns)
        if last is not None:
            value = eval(compile(last, name, "eval"), ns)
            if value is not None:
                ns["_"] = value
                print(repr(value))
        return 0
    except SystemExit as e:
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        if e.code is None:
            return 0
        if isinstance(e.code, int):
            return e.code & 0xFF
        print(e.code, file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        print("KeyboardInterrupt", file=sys.stderr)
        return 130
    except BaseException:
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        etype, value, tb = sys.exc_info()
        # Without the frames of this file.
        while tb is not None and tb.tb_frame.f_code.co_filename != name:
            tb = tb.tb_next
        traceback.print_exception(etype, value, tb)
        return 1


def _main():
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    requests = os.fdopen(3, "rb")
    os.set_inheritable(3, False)
    ns = {"__name__": "__main__", "__builtins__": __builtins__}
    count = 0
    while True:
        line = requests.readline()
        if not line:
            return
        req = json.loads(line)
        count += 1
        try:
            status = _run(req["code"], "<cell %d>" % count, ns)
        except KeyboardInterrupt:
            status = 130
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        for stream in (sys.stdout, sys.stderr):
            try:
                stream.flush()
            except Exception:
                pass
        mark = (_MARK + req["nonce"] + ":").encode()
        os.write(1, mark + str(status).encode() + b"\x00")
        os.write(2, mark + b"\x00")


_main()
