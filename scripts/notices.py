"""Write the licenses of modules used by the current target, from the verified Go cache."""
import json
from pathlib import Path
import subprocess


def go(*args):
    return subprocess.check_output(["go", *args], text=True).strip()


def emit(folder, label):
    files = sorted(
        item for item in Path(folder).iterdir()
        if item.is_file() and item.name.lower().split(".")[0] in
        {"license", "licence", "copying", "notice", "license-mit", "license-apache"}
    )
    if not files:
        raise SystemExit(f"Missing license for {label}")
    for item in files:
        print(f"\n=== {label} / {item.name} ===\n")
        print(item.read_text(encoding="utf-8"))


print(Path("THIRD_PARTY.md").read_text(encoding="utf-8"))
emit(go("env", "GOROOT"), go("env", "GOVERSION"))
modules = go("list", "-deps", "-json=Module", "./cmd/agentlog")
decoder = json.JSONDecoder()
seen = set()
while modules:
    package, end = decoder.raw_decode(modules)
    modules = modules[end:].lstrip()
    module = package.get("Module")
    if not module or module["Path"] in seen or module.get("Main"):
        continue
    seen.add(module["Path"])
    emit(module["Dir"], module["Path"] + "@" + module["Version"])
