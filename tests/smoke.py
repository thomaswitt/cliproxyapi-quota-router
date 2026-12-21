"""Load the store ZIP's native library and register it using CLIProxyAPI ABI v1."""

import ctypes as c
import json
import platform
import subprocess
import sys
from pathlib import Path
from tempfile import TemporaryDirectory
from zipfile import ZipFile


class Buffer(c.Structure):
    _fields_ = [("ptr", c.c_void_p), ("size", c.c_size_t)]


Call = c.CFUNCTYPE(c.c_int, c.c_char_p, c.c_void_p, c.c_size_t, c.POINTER(Buffer))
Release = c.CFUNCTYPE(None, c.c_void_p, c.c_size_t)
Shutdown = c.CFUNCTYPE(None)


class Host(c.Structure):
    _fields_ = [
        ("version", c.c_uint32),
        ("context", c.c_void_p),
        ("call", c.c_void_p),
        ("release", c.c_void_p),
    ]


class Plugin(c.Structure):
    _fields_ = [
        ("version", c.c_uint32),
        ("call", Call),
        ("release", Release),
        ("shutdown", Shutdown),
    ]


def register(library, version):
    module = c.CDLL(str(library))
    init = module.cliproxy_plugin_init
    init.argtypes = [c.POINTER(Host), c.POINTER(Plugin)]
    init.restype = c.c_int
    host, plugin = Host(version=1), Plugin()
    assert init(c.byref(host), c.byref(plugin)) == 0
    assert plugin.version == 1 and plugin.call and plugin.release and plugin.shutdown
    try:
        # With the plugin disabled, registration returns its metadata without starting a worker.
        request = b'{"schema_version":12}'
        response = Buffer()
        assert (
            plugin.call(b"plugin.register", request, len(request), c.byref(response))
            == 0
        )
        try:
            data = json.loads(c.string_at(response.ptr, response.size))
        finally:
            plugin.release(response.ptr, response.size)
        assert data["ok"], data
        meta = data["result"]["metadata"]
        assert (meta["Name"], meta["Version"]) == ("weekly-quota-router", version), meta
    finally:
        plugin.shutdown()


def check_archive(archive):
    system = platform.system().lower()
    machine = platform.machine().lower()
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(machine, machine)
    name, version, zip_system, zip_arch = archive.stem.split("_")
    assert (name, zip_system, zip_arch) == ("weekly-quota-router", system, arch), (
        archive
    )
    ext = {"darwin": "dylib", "linux": "so", "windows": "dll"}[system]
    member = name + "." + ext
    with TemporaryDirectory() as work, ZipFile(archive) as package:
        for required in (member, "README.md", "TECHNICAL-BACKGROUND.md", "docs/projects.md",
                         "scripts/quota-project", "scripts/quota-issues", "scripts/quota-review"):
            assert package.namelist().count(required) == 1, package.namelist()
        assert package.testzip() is None
        library = package.extract(member, work)
        # Windows keeps the DLL mapped until the child exits.
        subprocess.run(
            [sys.executable, __file__, "--load", library, version],
            check=True,
            timeout=30,
        )
    print(f"Verified {archive.name} through CLIProxyAPI ABI v1")


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "--load":
        register(Path(sys.argv[2]), sys.argv[3])
    elif len(sys.argv) == 2:
        check_archive(Path(sys.argv[1]))
    else:
        sys.exit("Usage: python tests/smoke.py PATH_TO_STORE_ZIP")
