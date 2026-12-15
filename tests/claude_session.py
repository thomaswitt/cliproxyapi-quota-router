"""Run an ordinary interactive Claude Code session with a temporary local forecast."""

import json
import shlex
import subprocess
import sys
import tempfile
from pathlib import Path


def main():
    if not sys.stdin.isatty():
        sys.exit("Use an interactive terminal. This check never sends prompts.")
    with tempfile.TemporaryDirectory(prefix="quota-status-") as folder:
        binary = Path(folder) / "quota-status"
        subprocess.run(
            ["go", "build", "-o", binary, "."],
            cwd=Path(__file__).resolve().parents[1],
            check=True,
        )
        command = shlex.join([str(binary), "--statusline", str(binary) + ".db"])
        settings = {"statusLine": {"type": "command", "command": command}}
        try:
            return subprocess.call(["claude", "--settings", json.dumps(settings)])
        except KeyboardInterrupt:
            return 130


if __name__ == "__main__":
    sys.exit(main())
