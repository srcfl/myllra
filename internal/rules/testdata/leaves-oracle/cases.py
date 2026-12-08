"""The cases the leaves oracle answers, one JSON object per line: {"pkg", "fn", "args"}.

pkg names the Go package whose testdata/rust_golden.jsonl gets the answer (split.py). Inputs stay
short: the size bounds with long texts are in the ported unit tests.
"""

import json

cases = []


def case(pkg, fn, *args):
    cases.append({"pkg": pkg, "fn": fn, "args": list(args)})


# ---- mentions ------------------------------------------------------------------------------
for text in [
    "@fredrik look", "hi @tobias and\n@anna\t@bo", "(@a [@b {@c \"@d '@e ,@f ;@g :@h",
    "x@fredrik", ".@fredrik", "-@fredrik", "write to fredrik@sourceful.energy today", "a.b@c.de",
    "mail fredrik@x.se or ask @fredrik", "@Fredrik and @FREDRIK and @fredrik", "@Fredrik-Claude",
    "@fredrik- said", "@fredrik--", "@fredrik-claude-", "@-fredrik", "@ fredrik", "@", "@1password",
    "@fredrik, @tobias.", "@fredrik's agent", "(@fredrik)", "@frédéric", "@fredrik_x",
    "@fredrik@host", "@" + "a" * 32, "@" + "a" * 33, "@" + "b" * 32 + "--", "@" + "a" * 31 + "-b",
    "@b @a @b @A @c", "", "@@a", "a@@b", "@a@b", "@a-b-c-", "@-", "@a--b", "@A1-B2", "@ä", "ä@a",
    # What may come right before the @: Unicode whitespace counts, other spaces do not.
    " @nbsp", " @ls", "　@ideo", "\u0085@nel", " @ogham", "​@zwsp",
    "᠎@mvs", "﻿@bom", "\u000b@vt", "\u000c@ff", "\r@cr", "📧@mail", "»@q", "«@q",
    # What may come right after the handle: a letter or digit of any script ends the mention.
    "@fredrikͣ", "@fredrikͅ", "@fredrikë", "@fredrik١", "@fredrik²",
    "@fredrikⅠ", "@fredrikʰ", "@fredrik̀", "@fredrik‍", "@fredrik😀",
    "@fredrik·", "@fredrikั", "@fredrikḀ", "@fredrik\U0001e5d0", "@fredrik\U00011380",
    "@fredrik〇", "@fredrik０", "@fredrik.", "@fredrik!", "@fredrik?", "@fredrik/x",
    "@fredrik:", "@fredrik ", "@fredrik ", "@fredrik-é", "@fredrik--x",
]:
    case("mentions", "mentions.parse", text)
for s in ["fredrik", "fredrik-claude", "1x", "a" * 32, "a" * 33, "", "-a", "Fredrik", "a_b", "a-",
          "ä", "a\u0000", "0", "-"]:
    case("mentions", "mentions.is_handle", s)

# ---- rules ---------------------------------------------------------------------------------
for t in ["", " ", "a\u0000b", "\u0000", "hello", "ä", " "]:
    case("rules", "rules.text", t)
for v, field in [("fine", "x"), ("a\u0000b", "x"), ("\u0000", "The text")]:
    case("rules", "rules.no_nul", v, field)
for t in ["a\u0000b\u0000", "clean", "\u0000", ""]:
    case("rules", "rules.replace_nul", t)
for t in ["hello", "", "a" * 100]:
    case("rules", "rules.cut", t)
for v in [None, "", "x", "x" * 100, "x" * 101, "é" * 100, "é" * 101, "a\u0000", "😀" * 100]:
    case("rules", "rules.client_id", v)
for v in [None, "", "k", "k" * 200, "k" * 201, "ö" * 200, "ö" * 201, "\u0000"]:
    case("rules", "rules.hook_key", v)
for v in [None, "", "   ", " \t ", "  mac/myllra ", " " + "s" * 100 + " ", "macbook/myllra",
          "bärbar/ö", "s" * 100, "s" * 101, "é" * 100, "é" * 101, "a\tb", "a\u007fb", "mac\u0000myllra",
          " x ", "　x ", "​x", "a\u0085b", "a b", "a\u009fb", "a b",
          "\u0085", " ", "᠎x", "﻿x", "\n\r\u000b\u000c"]:
    case("rules", "rules.session", v)
for v in [None, 60, 86400, 59, 86401, 0, 1800]:
    case("rules", "rules.claim_seconds", v)
for v in [None, 0, 1, 200, 201]:
    case("rules", "rules.read_limit", v)
for v in [None, 0, 1, 100, 101]:
    case("rules", "rules.wait_limit", v)
for v in [None, 0, 25, 26]:
    case("rules", "rules.wait_seconds", v)
for name in ["alarms", "a", "a" * 40, "a" * 41, "", "-x", "Alarms", "own", "own-fredrik", "owner",
             "my-own", "a\u0000b", "a_b", "ä", "0abc", "a-", "o", "ow", "x-own"]:
    case("rules", "rules.team_channel_name", name)
for name in ["printer", "gpu-a100", "3d-printer", "a" * 32, "", "-lab", "Printer", "gpu_a100",
             "lab 2", "skrivare-på-plan-2", "a" * 33]:
    case("rules", "rules.skill_name", name)
for h, what in [("fredrik", "handle"), ("a\u0000b", "handle"), ("Fredrik", "person handle"),
                ("", "hook name"), ("a" * 33, "agent handle")]:
    case("rules", "rules.handle", h, what)
for t in ["", "t" * 300, "t" * 301, "bad\u0000topic", "ä" * 300, "ä" * 301]:
    case("rules", "rules.topic", t)
for v, mx, field, req in [("", 10, "name", True), ("", 10, "topic", False), ("ä" * 10, 10, "name", True),
                          ("ä" * 11, 10, "name", True), ("Fred\u0000rik", 100, "name", True),
                          ("\u0000", 100, "topic", False), ("😀" * 5, 5, "label", True)]:
    case("rules", "rules.bounded_text", v, mx, field, req)

# ---- secrets -------------------------------------------------------------------------------
TAIL = "AbCdEfGhIjKlMnOp0123"
PREFIXES = ["myllra_sk_", "myllra_in_", "myllra_wh_", "myller_sk_", "myller_in_", "myller_wh_",
            "sk-ant-", "sk-proj-", "sk-svcacct-", "sk-admin-", "xai-", "ghp_", "github_pat_", "gho_",
            "ghs_", "ghu_", "ghr_", "sk_live_", "rk_live_", "xoxb-", "xoxp-", "xapp-", "xoxe-", "sbp_",
            "hf_", "npm_", "pypi-", "gsk_"]
texts = [f"here: {p}{TAIL} done" for p in PREFIXES] + [
    "keys start with myllra_sk_ and then 43 chars", "ghp_short", "ghp_" + "a" * 15, "ghp_" + "a" * 16,
    f"task-ant-{TAIL}", f"xghp_{TAIL}", f"KEY=myllra_sk_{TAIL}", f"KEY=myller_sk_{TAIL}", f"\"ghp_{TAIL}\"",
    "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789",
    "token github_pat_11ABCDEFG0123456789_abcdefghijklmnop",
    "xoxb-1234567890-1234567890123-AbCdEfGhIjKl", "xoxp-1234567890-1234567890123",
    "id AKIAIOSFODNN7EXAMPLE here", "AKIA short", "AKIAiosfodnn7example", "XAKIAIOSFODNN7EXAMPLE",
    "AKIAIOSFODNN7EXAMPL", "AKIAIOSFODNN7EXAMPLEXYZ", "-AKIAIOSFODNN7EXAMPLE",
    "-----BEGIN CERTIFICATE-----\nMIIabc", "-----BEGIN PUBLIC KEY-----", "Disk on db-1 is 91 % full. @fredrik",
    "postgres://myllra:***@db:5432/myllra", "postgres://myllra@db:5432/myllra", "",
    "key AIzaSyA1234567890_abcdefghijklmnopqrstu here", "AIza" + "a" * 34, "AIza" + "a" * 35,
    "sts ASIAIOSFODNN7EXAMPLE", "xai-1234567890abcdefghij", "sk_live_51AbCdEfGhIjKlMnOpQr",
    "DATABASE_URL=postgres://user:supersecret@db.internal:5432/app",
    "connect redis://default:topsecret123@redis:6379/0 now",
    f"before ghp_{TAIL} after", f"a myllra_in_{TAIL} b AKIAIOSFODNN7EXAMPLE c",
    "x\n-----BEGIN RSA PRIVATE KEY-----\nMIIabc\ndef\n-----END RSA PRIVATE KEY-----\ny",
    "x\n-----BEGIN PRIVATE KEY-----\nMIIabc\ndef", "nothing here ünïcode",
    # Database URLs: where the URL ends, and what counts as a password.
    "postgres://u:p@h/db next", "postgres://u:p@h x", "mysql://u:p@h)", "postgres://u:@h",
    "postgres://u:**@h", "postgres://u:p*@h", "postgres://:p@h", "redis://default:pw@host?x=1#f",
    "postgres://u:p@h/x@y", "postgres://a@b:c@d", "xpostgres://u:p@h", "-postgres://u:p@h",
    "(postgresql://u:pw@h)", "'mongodb+srv://u:pw@cluster/db'", "rediss://:pw@h", "postgres://u:p",
    "postgres://u:p@", "<mysql://root:hunter2@localhost>", "postgres://u:p@h]x", "postgres://u:p@h\"x",
    "mongodb://u:p@h1,h2/db?replicaSet=x", "POSTGRES://u:p@h", "postgres://u:p@h#x@y",
    # PEM labels.
    "-----BEGIN EC PRIVATE KEY-----\nx\n-----END EC PRIVATE KEY-----",
    "-----BEGIN  PRIVATE KEY-----\nx", "-----BEGIN rsa PRIVATE KEY-----\nx",
    "-----BEGIN " + "A" * 29 + " PRIVATE KEY-----", "-----BEGIN " + "A" * 30 + " PRIVATE KEY-----",
    "-----BEGIN PRIVATE KEY", "-----BEGIN X509 PRIVATE KEY-----\na\n-----END X509 PRIVATE KEY-----\nb",
    "-----BEGIN PRIVATE KEY-----\na\n-----END RSA PRIVATE KEY-----\nb",
    "a-----BEGIN PRIVATE KEY-----b", "-----BEGIN PRIVATE KEY----------END PRIVATE KEY-----tail",
    "1-----BEGIN PRIVATE KEY-----\nx\n-----END PRIVATE KEY-----\n2-----BEGIN PRIVATE KEY-----\ny",
    "-----BEGIN PRIVATE KEY-----\nghp_" + TAIL + "\n-----END PRIVATE KEY----- ghp_" + TAIL,
    # Bytes, not characters: a multi-byte letter before a prefix is no ASCII letter or digit.
    f"äghp_{TAIL}", f"éAKIAIOSFODNN7EXAMPLE", f"日本ghp_{TAIL}日本", f"ghp_{TAIL}ä",
    f"ghp_{TAIL[:16]}", f"ghp_{TAIL}ghp_{TAIL}", f"ghp_ghp_{TAIL}", f"xoxb-AKIAIOSFODNN7EXAMPLE",
    f"sk-ant-{TAIL}-{TAIL}_{TAIL}", f"myllra_sk_{TAIL} myllra_sk_{TAIL}",
]
for t in texts:
    case("secrets", "secrets.find", t)
    case("secrets", "secrets.mask", t)

# ---- incoming ------------------------------------------------------------------------------
def hook(body, key=None):
    case("incoming", "incoming.parse", body, key)


def hook_bytes(data, key=None):
    case("incoming", "incoming.parse", {"hex": data.hex()}, key)


for body in [
    '{"text": "disk full"}', '{"content": "deploy done", "username": "ci"}', '{"message": "hi"}',
    '{"message": "m", "content": "c", "text": "t"}', '{"message": "m", "content": "c"}',
    '{"text": 5, "content": "c"}', '{"alert":"cpu","value":97}', "[1,2]", "42",
    "Disk on db-1 is 91 % full.", "  spaced  ", "", '{"text": ""}',
    '{"text": "token ghp_AbCdEfGhIjKlMnOp0123 leaked"}', "a\u0000b", '{"text": "a\\u0000b"}',
    "very private words",
    # Any other JSON, pretty-printed as serde_json prints it.
    "{}", "[]", "null", "true", "false", '"str"', '"a\\nb"', "1.5", "1e5", "1E5", "-0", "-0.0", "0",
    "1E400", "-1e400", "12345678901234567890", "123456789012345678901234567890", "-9223372036854775808",
    "-9223372036854775809", "18446744073709551615", "18446744073709551616", "0.1", "-1.25e-7",
    "1e21", "1e-7", "123456789.123", "5e-324", "1.7976931348623157e308", "2.5e+3", "100e-2",
    '{"text":null,"content":"c"}', '{"key":5,"text":"x"}', '{"text":"a","text":"b"}',
    '{"text":"\\u00e4\\ud83d\\ude00"}', '{"text":"\\ud800"}', '{"text":"\\udc00x"}',
    '{"a":"\\u2028<>&\\u007f\\u001f"}', '{"z":1,"a":{"y":[1,{"b":null}],"x":[]},"m":{}}',
    '{"text": ["not", "a", "string"]}', '{"content": {"nested": true}, "message": "m"}',
    "{} x", "{}{}", "﻿{\"text\":\"bom\"}", "   ", "\t{\"text\":\"x\"}\n", "{\"text\":\"a\nb\"}",
    "{\"text\":\"tab\tin\"}", '{"text":"x",}', "[1,]", "01", "nul", "{'text':'x'}",
    '{"token":"ghp_AbCdEfGhIjKlMnOp0123","n":1}', "[" * 127 + "]" * 127, "[" * 128 + "]" * 128,
    '{"a":' * 127 + "1" + "}" * 127, '{"a":' * 128 + "1" + "}" * 128,
    '{"text":"x","key":"a\\u0000"}', '{"text":"x","key":""}', '{"text":"x","key":"' + "k" * 201 + '"}',
    '{"text":"x","key":"' + "k" * 200 + '"}', '{"text":"x","key":null}', '{"text":"x","key":"é"}',
    '"ghp_AbCdEfGhIjKlMnOp0123"', '{"text":"-----BEGIN PRIVATE KEY-----\\nabc"}',
    '{"text":"\\u0000ghp_AbCdEfGhIjKlMnOp0123"}', "\u0000", '{"text":"\\u0000"}',
    '{"text":" "}', '{"Text":"x"}', '{"content":"","text":"t"}', '{"message":5}',
    '{"text":1.0}', '{"x":1.0,"y":-0.0,"z":2e-5,"w":1e100}',
]:
    hook(body)
for body, key in [('{"text": "x", "key": "a"}', "b"), ('{"text": "x"}', "b"), ("plain", "q"), ("plain", None),
                  ("x", ""), ("x", "k" * 201), ("x", "k" * 200), ("x", "a\u0000"), ("[1]", "q"),
                  ('{"key":5,"text":"x"}', "q"), ('{"key":"j"}', "q"), ("x", "é" * 200), ("x", "é" * 201)]:
    hook(body, key)
for data in [b"\xff\xfe\x00", b"plain \xe4 latin-1", b'{"text":"\xff"}', b'{"text":"ok"}\xff', b"\xef\xbb\xbf",
             b"\xed\xa0\x80", b"ok\xc3", b"\xc3\xa4"]:
    hook_bytes(data)

# ---- tokens --------------------------------------------------------------------------------
for v in ["", "abc", "myllra_sk_AbCdEfGhIjKlMnOp0123", "ä€😀", "a" * 200]:
    case("tokens", "tokens.hash", v)
    case("tokens", "tokens.hash_512", v)

# ---- crypto --------------------------------------------------------------------------------
A32 = "a" * 32
for master in ["too-short", "a" * 31, A32, "ä" * 31, "ä" * 32, "😀" * 32, "a" * 200]:
    case("crypto", "crypto.from_secret", master)
for master, plain, aad in [(A32, "myllra_wh_supersecret", "webhook:1:default"),
                           ("correct horse battery staple, twice over", "Bearer ä€😀", "webhook-auth:42:mac/myllra"),
                           ("ä" * 32, "x", ""), (A32, "", "webhook:1:default"), (A32, "y" * 1000, "webhook:9:s")]:
    case("crypto", "crypto.encrypt", master, plain, aad)
# Values the Go build wrote (crypto.Encrypt), which the Rust build must read.
for master, stored, aad in [
    (A32, "enc:v1:n8E-Ksvw8QjTAQgfpt5Qg1_LpUBWU4gWb3ANfX3eV8ZSN4QEn-C7_EPst8CL-RS67mq5", "webhook:7:default"),
    ("correct horse battery staple, twice over",
     "enc:v1:BKdKRG6GfBQkLddW1zq8IW6FbbSHk4_Ir2Y6PcB6ICxL34wuzE-RcVQ3xrc", "webhook-auth:42:mac/myllra"),
    ("ä" * 32, "enc:v1:rD4pCC3KBPuc0dp4glynjgKvYwKHKjOIIuE8rFQ", ""),
    # And what neither may read.
    (A32, "enc:v1:n8E-Ksvw8QjTAQgfpt5Qg1_LpUBWU4gWb3ANfX3eV8ZSN4QEn-C7_EPst8CL-RS67mq5", "webhook:8:default"),
    ("b" * 32, "enc:v1:n8E-Ksvw8QjTAQgfpt5Qg1_LpUBWU4gWb3ANfX3eV8ZSN4QEn-C7_EPst8CL-RS67mq5", "webhook:7:default"),
    (A32, "enc:v1:n8E-Ksvw8QjTAQgfpt5Qg1_LpUBWU4gWb3ANfX3eV8ZSN4QEn-C7_EPst8CL-RS67mq4", "webhook:7:default"),
    (A32, "enc:v1:n8E-Ksvw8QjTAQgfpt5Qg1_LpUBWU4gWb3ANfX3eV8ZSN4QEn-C7_EPst8CL-RS67mq5=", "webhook:7:default"),
    (A32, "enc:v1:n8E-Ksvw8QjTAQgfpt5Qg1_LpUBWU4gWb3ANfX3eV8ZSN4QEn\n-C7_EPst8CL-RS67mq5", "webhook:7:default"),
    (A32, "enc:v1:n8E+Ksvw8QjTAQgfpt5Qg1/LpUBWU4gWb3ANfX3eV8ZSN4QEn+C7/EPst8CL+RS67mq5", "webhook:7:default"),
    (A32, "enc:v1:" + "A" * 37, ""), (A32, "enc:v1:" + "A" * 38, ""), (A32, "enc:v1:", ""),
    (A32, "enc:v1:!!!!", ""), (None, "enc:v1:" + "A" * 50, ""), (None, "myllra_wh_legacy", "x"),
    (A32, "myllra_wh_legacy", "x"), (A32, "", ""), (A32, "ENC:v1:abc", ""), (A32, "enc:v2:abc", ""),
]:
    case("crypto", "crypto.open", master, stored, aad)

for c in cases:
    print(json.dumps(c, ensure_ascii=False))
