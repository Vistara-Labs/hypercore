"""Create a real guest, round-trip binary data, and stop it."""
import os
from pathlib import Path
from hypercore import Hypercore

api = Hypercore(Path(os.environ["HYPERCORE_TOKEN_FILE"]).read_text(),
                int(os.environ.get("HYPERCORE_HTTP_PORT", "8002")))
vm = api.create(os.environ.get("HYPERCORE_RESTORE_POOL", ""))
try:
    if vm not in api.list():
        raise RuntimeError("Created VM missing from API namespace")
    code, stdout, stderr = api.exec(vm, ["printf", "%s", "hypercore-ready"])
    if (code, stdout, stderr) != (0, b"hypercore-ready", b""):
        raise RuntimeError("Guest marker or exit status mismatch")
    path = "/tmp/hypercore sdk 'roundtrip'"
    payload = b"verified\x00\xff\n"
    api.write_file(vm, path, payload)
    if api.read_file(vm, path) != payload:
        raise RuntimeError("Binary file round trip failed")
    print("PASS Python create, list, guest marker, binary write and read")
finally:
    api.delete(vm)
if vm in api.list():
    raise RuntimeError("VM still present after delete")
print("PASS Python delete")
