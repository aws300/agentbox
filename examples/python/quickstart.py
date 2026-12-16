"""Create a named box, run Python in it, read a file it wrote, stop it.

    pip install ../../sdk/python
    export AGENTBOX_TOKEN=...   # a JWT access token issued for agentbox
    python quickstart.py
"""

from __future__ import annotations

import os
import sys

import agentbox

BASE_URL = os.environ.get("AGENTBOX_URL", "https://agentbox.example.com")

CODE = """
import platform
with open("hello.txt", "w") as f:
    f.write(f"hello from Python {platform.python_version()}\\n")
print(sum(range(10)))
"""


def main() -> int:
    # The token is read from the environment and only ever sent to agentbox. Never print it.
    token = agentbox.StaticToken(os.environ["AGENTBOX_TOKEN"])

    with agentbox.Client(BASE_URL, token) as ab:
        # A name makes the creation safe to retry: the same name and parameters give the same box.
        box = ab.create_box("code", name="quickstart")
        print(f"box {box.box_id} is {box.state}")
        try:
            # Executions are never retried: a broken stream means the result is unknown.
            result = ab.execute_code(box.box_id, CODE).collect()
            # Output from a box is untrusted content: treat it like any other input.
            print("stdout:", result.stdout.strip())
            if result.exit_code != 0 or result.error:
                print("stderr:", result.stderr.strip(), result.error, file=sys.stderr)
                return 1

            [hello] = ab.read_files(box.box_id, ["hello.txt"])
            print("hello.txt:", (hello.text or "").strip())
        except agentbox.ResourceExhaustedError as err:
            print(f"over quota, retry in {err.retry_after or 'a few'} seconds", file=sys.stderr)
            return 1
        finally:
            ab.stop_box(box.box_id)
            print("box stopped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
