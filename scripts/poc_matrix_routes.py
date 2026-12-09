#!/usr/bin/env python3
import re
import sys
from pathlib import Path


def add_matrix_routes(source, routes):
    head, marker, tail = source.partition("\n  routers:\n")
    if not source.startswith("http:\n") or not marker or re.search(r"(?m)^\S[^\n]*:", head[6:]):
        raise ValueError("POC ingress requires an HTTP router table")
    for service in ("alkemio-server", "file-service"):
        if f"\n    {service}:\n" not in head:
            raise ValueError(f"POC ingress requires the {service} service")
    if "    native-matrix-" in source:
        raise ValueError("native Matrix routes already installed")
    return head + marker + routes.rstrip("\n") + "\n\n" + tail


if __name__ == "__main__":
    target, table = map(Path, sys.argv[1:])
    target.write_text(add_matrix_routes(target.read_text(), table.read_text()))
