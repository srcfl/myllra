import json, sys

golden = json.load(open(sys.argv[1]))
generic = {"Sample", "Inner", "Numbers", "Strict", "Lone", "Three", "One", "Times", "Page", "Route", "Plain",
           "Value", "VecI64", "OptI64", "String", "MapValue", "Bool", "F64", "U8", "Tagged"}
jsonx = [c for c in golden if c["target"] in generic]
api = [c for c in golden if c["target"] not in generic]
for path, cases in [(sys.argv[2], jsonx), (sys.argv[3], api)]:
    with open(path, "w") as f:
        json.dump(cases, f, ensure_ascii=False, indent=1)
        f.write("\n")
print(len(jsonx), len(api))
