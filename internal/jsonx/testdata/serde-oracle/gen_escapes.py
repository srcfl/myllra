import json, sys

rows = json.load(open(sys.argv[1]))
inside = [(s, e) for p, s, e in rows if p == "inside"]
start = [(s, e) for p, s, e in rows if p == "start"]
assert inside == start, "Rust escapes a char the same way wherever it stands"

out = []
out.append("// Code generated from testdata/rust_debug_escapes.json by ../jsonx/testdata/serde-oracle; DO NOT EDIT.")
out.append("")
out.append("package rustcompat")
out.append("")
out.append("// rustEscapedRanges are the chars, first and last of each run, that Rust 1.95's Debug for str")
out.append("// writes as \\u{…}: those its tables call not printable or grapheme extending. Go's own Unicode")
out.append("// tables are older than Rust's, so they cannot stand in for these.")
out.append("var rustEscapedRanges = [...][2]rune{")
line = "\t"
for s, e in inside:
    item = "{0x%X, 0x%X}," % (s, e)
    if len(line) + len(item) + 1 > 96:
        out.append(line.rstrip())
        line = "\t"
    line += item + " "
out.append(line.rstrip())
out.append("}")
open(sys.argv[2], "w").write("\n".join(out) + "\n")
print(len(inside))
