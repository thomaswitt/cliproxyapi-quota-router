"""Exercise distinct CLIProxyAPI source trees using the loopback integration suite.

python3 tests/compatibility.py STOCK ADVISOR OBSERVER --restore PATCHED --official OFFICIAL
"""

import argparse
import os
import re
import subprocess
import sys
from pathlib import Path


def verify(role, source):
    abi = (source / "sdk/pluginabi/types.go").read_text(encoding="utf-8")
    rpc = (source / "internal/pluginhost/rpc_schema.go").read_text(encoding="utf-8")
    schema = re.search(r"\bSchemaVersion\s+uint32\s*=\s*(\d+)", abi)
    if not schema:
        raise ValueError(f"{source}: unknown plugin schema")
    version = int(schema[1])
    expected = {"stock": 13, "advisor": 14, "observer": 15, "restore": 15, "official": 16}[role]
    markers = (
        ("SchemaVersionSessionBindingAdvisor" in abi, expected >= 14),
        ("SchemaVersionSessionBindingOutcomeObserver" in abi, expected >= 15),
        ('"session_binding.outcome"' in abi, expected >= 15),
        ("binding_restore_supported" in rpc, role == "restore"),
        ("SchemaVersionSessionBindingRestore" in abi, expected >= 16),
        ('"session_binding.restore.lookup"' in abi, expected >= 16),
        ('"session_binding.restore.event"' in abi, expected >= 16),
        ('"session_binding.restore.release"' in abi, expected >= 16),
    )
    if min(version, 16) != expected or any(found != required for found, required in markers):
        raise ValueError(f"{source}: schema {version} or capabilities do not match {role}")


def exercise(role, source, migrate_from=None):
    env = os.environ.copy()
    for key in ("QR_TEST_AFFINITY", "QR_MIGRATE_FROM", "PYTHONOPTIMIZE"):
        env.pop(key, None)
    if migrate_from:
        env["QR_MIGRATE_FROM"] = str(migrate_from)
    print(f"Testing {role} ({source})", flush=True)
    subprocess.run(
        [sys.executable, "-u", Path(__file__).with_name("integration.py"), source],
        check=True,
        env=env,
    )


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("stock", type=Path, help="stock v8.1.28 (schema 13)")
    cli.add_argument("advisor", type=Path, help="advisor only (schema 14)")
    cli.add_argument("observer", type=Path, nargs="?", help="outcome observer without restore")
    cli.add_argument("--restore", type=Path, help="observer plus local restore patch")
    cli.add_argument("--official", type=Path, help="official session binding restorer (schema 16+)")
    args = cli.parse_args()
    if not (args.observer or args.restore or args.official):
        cli.error("provide at least one observer or restore tree")
    hosts = {role: path.resolve() for role, path in vars(args).items() if path}
    try:
        for role, source in hosts.items():
            verify(role, source)
    except (OSError, ValueError) as error:
        cli.error(str(error))
    for role, source in hosts.items():
        exercise(role, source)
    if args.observer:
        exercise("advisor → observer", hosts["observer"], hosts["advisor"])
    if args.restore:
        exercise("stock → restore", hosts["restore"], hosts["stock"])
        if args.observer:
            exercise("restore → observer", hosts["observer"], hosts["restore"])
    if args.official and args.restore:
        exercise("restore → official", hosts["official"], hosts["restore"])


if __name__ == "__main__":
    main()
