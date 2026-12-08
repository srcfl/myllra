"""Splits the oracle's answers by package: split.py <answers.jsonl> <internal dir>.

Each package gets testdata/rust_golden.jsonl, one case per line, as the oracle wrote it.
"""

import json
import os
import sys

by_pkg = {}
with open(sys.argv[1], encoding="utf-8") as answers:
    for line in answers:
        if line.strip():
            by_pkg.setdefault(json.loads(line)["pkg"], []).append(line)
for pkg, lines in sorted(by_pkg.items()):
    path = os.path.join(sys.argv[2], pkg, "testdata", "rust_golden.jsonl")
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as out:
        out.writelines(lines)
    print(pkg, len(lines))
