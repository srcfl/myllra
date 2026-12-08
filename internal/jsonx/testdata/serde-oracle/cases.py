import json, sys

cases = []

def add(mode, target, inp=None, hexs=None):
    c = {"mode": mode, "target": target}
    if hexs is not None:
        c["hex"] = hexs
    else:
        c["input"] = inp
    cases.append(c)

def S(target, *inputs):
    for i in inputs:
        add("slice", target, i)

def V(target, *inputs):
    for i in inputs:
        add("value", target, i)

def Q(target, *inputs):
    for i in inputs:
        add("query", target, i)

# ---- Sample: struct rules, syntax errors, positions -------------------------------------
S("Sample",
  '{"text":"hi"}', '{}', '{ }', ' \n {\n\n }', '{"text":5}', '{"text":null}', '{"text":true}',
  '{"text":false}', '{"text":[1]}', '{"text":{}}', '{"text":-1.5}', '{"text":1e400}', '{"text":-1e400}',
  '{"text":01}', '{"text":"a\\u0000b"}', '{"text":"\\ud800"}', '{"text":"\\udc00"}',
  '{"text":"\\ud83d\\ude00"}', '{"text":"\\ud83dx"}', '{"text":"\\ud83d\\x"}', '{"text":"\\ud83d\\u0041"}',
  '{"text":"\\ud83d', '{"text":"\\ud83d\\', '{"text":"\\u12', '{"text":"\\u12G4"}', '{"text":"\\x"}',
  '{"text":"abc', '{"text":"a\nb"}', '{"text":"a\tb"}', '{"text":"hi","text":"ho"}',
  '{"text":"hi" , "text" : "ho"}', '{"text":"hi",}', '{"text":"hi" "x":1}', '{"text" "hi"}',
  '{text:"hi"}', '{"text":"hi"} x', '{"text":"hi"}   ', '\n\n{"text":5}', '{"text":"hi"}\n,',
  '[]', '["hi"]', '["hi", 5]', '["hi",null,false,[],null,{},true,null]',
  '["hi",null,false,[],null,{},true,null,9]', '["hi",]', '["hi" 5]', '[', '["hi"',
  '"hi"', 'null', '5', '-5', '1.5', 'true', '', '   ', 'x', 'nul', 'nulx', '{', '{"', '{"text"',
  '{"text":', '{"text":"hi"', '{"text":"hi",', '{,}', '{"text":"hi",,}',
  '{"text":"hi","unknown":{"a":[1,2,{"b":null}],"c":"\\u0041\\n"}}',
  '{"text":"hi","unknown":[1,}', '{"text":"hi","unknown":1.}', '{"text":"hi","unknown":1e}',
  '{"text":"hi","unknown":1e+}', '{"text":"hi","unknown":-}', '{"text":"hi","unknown":01}',
  '{"text":"hi","unknown":tru}', '{"text":"hi","unknown":"\\uZZZZ"}', '{"text":"hi","unknown":"\\q"}',
  '{"text":"hi","unknown":"a\tb"}', '{"text":"hi","unknown":1e99999999999}', '{"text":"hi","unknown":[}',
  '{"text":"hi","unknown":{"a" 1}}', '{"text":"hi","unknown":{"a":1 "b":2}}', '{"text":"hi","unknown":{1:2}}',
  '{"text":"hi","unknown":[1 2]}', '{"text":"hi","unknown":', '{"text":"hi","unknown":[',
  '{"text":"hi","unknown":{', '{"text":"hi","unknown":{"a"', '{"text":"hi","unknown":{"a":',
  '{"text":"hi","unknown":x}', '{"text":"hi","unknown":"\\ud800"}',
  '{"text":"hi","reply_to":"5"}', '{"text":"hi","reply_to":5.0}', '{"text":"hi","reply_to":9223372036854775807}',
  '{"text":"hi","reply_to":9223372036854775808}', '{"text":"hi","reply_to":-9223372036854775808}',
  '{"text":"hi","reply_to":-9223372036854775809}', '{"text":"hi","reply_to":null}', '{"text":"hi","reply_to":nul}',
  '{"text":"hi","reply_to":-0}', '{"text":"hi","reply_to":[]}', '{"text":"hi","reply_to":{}}',
  '{"text":"hi","ask":"true"}', '{"text":"hi","ask":nul}', '{"text":"hi","ask":tRue}', '{"text":"hi","ask":1}',
  '{"text":"hi","ask":true}', '{"text":"hi","ask":null}',
  '{"text":"hi","tags":["a",1]}', '{"text":"hi","tags":"a"}', '{"text":"hi","tags":["a",]}',
  '{"text":"hi","tags":["a" "b"]}', '{"text":"hi","tags":[]}', '{"text":"hi","tags":null}', '{"text":"hi","tags":["a","b"]}',
  '{"text":"hi","inner":{"b":"x"}}', '{"text":"hi","inner":{"b":"x","a":1,"c":2}}', '{"text":"hi","inner":[]}',
  '{"text":"hi","inner":["x",2]}', '{"text":"hi","inner":["x"]}', '{"text":"hi","inner":["x",2,3]}', '{"text":"hi","inner":null}',
  '{"text":"hi","inner":{"a":1,"a":2}}', '{"text":"hi","inner":5}',
  '{"text":"hi","counts":{"a":1,"b":-1}}', '{"text":"hi","counts":{"b":1,"a":2,"b":3}}', '{"text":"hi","counts":{1:2}}',
  '{"text":"hi","counts":[]}', '{"text":"hi","counts":{"a":1,}}',
  '{"text":"hi","flag":false}', '{"text":"hi","flag":true}',
  '{"text":"hi","at":"2026-01-02T03:04:05Z"}', '{"text":"hi","at":"tomorrow"}', '{"text":"hi","at":5}',
  '{"text":"hi","at":null}', '{"text":"hi","at":"2026-01-02T03:04:05.5+01:00"}',
  '{"reply_to":"e\\u0301x\\u00a0\\u200b\\u2028\\ue000\\uffff\\ud83d\\ude00\\u00ad\\u0378\\u061c\'\\"\\\\\\t\\r\\n\\u0000\\u0007\\u007f\\u0085"}',
  '{"reply_to":"\\u0301x"}', '{"reply_to":"\\uff9e\\u3000\\u1680\\u180e\\ufeff\\u202e\\udb40\\udc01\\ud834\\udd65\\u0e33\\u0903\\u00e9"}',
  '{"reply_to":"Z\\u0308\\u20dd\\u200d\\u200c"}',
  '{"text":"\\/\\b\\f\\n\\r\\t\\"\\\\"}', '{"text":"a\\u00e9\\u4e2d\\ud83d\\ude00"}',
  '{"text":"hi","text":5}', '{"text":5,"text":"hi"}',
)
# invalid UTF-8 inside strings, as hex
def hx(b):
    return b.hex()
for raw in [b'{"text":"a\xffb"}', b'{"text":"\xe2\x82"}', b'{"text":"ab\\n\xc3("}', b'{"text":"hi","unknown":"\xff"}',
            b'{"text":"\xed\xa0\x80"}', b'{"text":"\xf0\x9f\x98"}', b'\xef\xbb\xbf{"text":"hi"}', b'{"text":"hi"}\x00']:
    add("slice", "Sample", hexs=hx(raw))

# ---- numbers ------------------------------------------------------------------------------
S("Numbers",
  '{"i8":127,"i16":-32768,"i32":2147483647,"i64":-9223372036854775808,"u8":255,"u16":65535,"u32":4294967295,"u64":18446744073709551615,"f64":1.5}',
  '{"i8":128}', '{"i8":-129}', '{"u8":256}', '{"u8":-1}', '{"u16":65536}', '{"i16":-32769}', '{"i32":2147483648}',
  '{"i32":-2147483649}', '{"u32":4294967296}', '{"u32":-1}', '{"u64":18446744073709551616}', '{"u64":-1}',
  '{"i64":-0}', '{"i64":1E2}', '{"i64":1e2}', '{"i32":1.0}', '{"u64":0.5}', '{"i64":-0.0}',
  '{"f64":1}', '{"f64":-0}', '{"f64":-0.0}', '{"f64":1.5e300}', '{"f64":1e-400}', '{"f64":1e308}', '{"f64":2e308}',
  '{"f64":123456789012345678901234567890}', '{"f64":0.1}', '{"f64":3.141592653589793238462643383279}',
  '{"f64":1e99999999999}', '{"f64":0e99999999999}', '{"f64":1e-99999999999}', '{"f64":-}', '{"f64":-a}',
  '{"f64":1.e5}', '{"f64":.5}', '{"f64":+1}', '{"f64":1.5e}', '{"f64":1.5e+}', '{"f64":1.5e-3}', '{"f64":1E+2}',
  '{"f64":9007199254740993}', '{"f64":0.30000000000000004}', '{"f64":1.7976931348623157e308}', '{"f64":4.9e-324}',
  '{"f64":2.2250738585072014e-308}', '{"f64":12345678901234567890.123}', '{"f64":0.000000000000000000000000000001}',
  '{"f64":"1"}', '{"f64":true}', '{"f64":100000000000000000000000}', '{"f64":1e22}', '{"f64":1e23}',
  '{"i64":18446744073709551616}', '{"i64":184467440737095516160}', '{"i64":-18446744073709551616}', '{"u8":1e2}',
  '{"i8":-0}', '{"u64":00}', '{"u64":-01}',
)

# ---- deny_unknown_fields, one field, empty --------------------------------------------------
S("Strict", '{"name":"x","extra":1}', '{"name":"x" , "extra" : 1}', '{"extra":1}', '{"name":"x","n":null}',
  '{"name":"x","n":5}', '{"n":5}', '{"name":"x","name":"y"}', '["x"]', '["x",5]', '[]', '{"name":"x","extra":}')
S("Lone", '{}', '{"a":1}', '[]', '[1]')
S("Three", '{"d":1}', '{}', '{"a":1,"b":2,"c":3}')
S("One", '[]', '[1,2]', '[1]', '[1,]', '{"x":1}', '{"x":"1"}', '{"y":1}')

# ---- Value ---------------------------------------------------------------------------------
S("Value",
  '{"b":1,"a":[1.5,-2,"x",null,true],"a":{}}', '1e400', '-0', '-0.0', '18446744073709551616', '18446744073709551615',
  '-9223372036854775808', '-9223372036854775809', '[1,2,]', '{"a":1,}', '{"a" 1}', '{1:2}', 'nul', '[', '{', '"',
  '"\\u00"', 'tru', '-', '01', '1.', '1e', '1e+', ' ', '[1 2]', '{"a":1 "b":2}', '1.5', '0.1', '1e21', '1e-7',
  '123456789012345678901234567890', '"a\\u0000"', '[[[]]]', '{"":{"":[]}}', '  true  ', 'false x', '[true}', '{"a":1]',
  '[1,,2]', '{"a"', '{"a":', '{"a":1', '[1', '"\\ud800\\ud800"', '1E400', '-1e-400',
  '[' * 126 + ']' * 126, '[' * 127 + ']' * 127, '[' * 128 + ']' * 128, '{"a":' * 127 + '1' + '}' * 127,
  '{"a":' * 128 + '1' + '}' * 128,
)
S("MapValue", '{"b":1,"a":2}', '[]', '{"a":1,"a":2}', 'null')
S("VecI64", '[1,2,3]', '[1,"2"]', '{}', '[]', 'null', '[1,2', '[-1,1.5]')
S("OptI64", 'null', '5', '"5"', 'nul', '', 'n')
S("String", '"x"', '5', '"\\u00e9"', 'null')
S("Bool", 'true', 'false', 'null', '"true"', 'TRUE', 't')
S("F64", '1', '1.5', '-0', '"x"', '1e400')
S("U8", '255', '256', '-1', '1.5', '"1"')
S("Sample", '{"text":"' + 'a' * 10 + '"}')
# Sample with an unknown field nested deeper than the recursion limit: ignore has no limit
S("Sample", '{"text":"hi","deep":' + '[' * 200 + ']' * 200 + '}')
S("Sample", '{"text":"hi","inner":' + '[' * 130 + '}')

# ---- times: chrono's relaxed RFC 3339 ---------------------------------------------------------
for t in ["2026-01-02T03:04:05Z", "2026-01-02t03:04:05z", "2026-01-02 03:04:05Z", "2026-01-02T03:04:05.123Z",
          "2026-01-02T03:04:05.123456789123Z", "2026-01-02T03:04:05.000000001Z", "2026-01-02T03:04:05.1Z",
          "2026-01-02T03:04:05+01:00", "2026-01-02T03:04:05+0100", "2026-01-02T03:04:05 +01:00",
          "2026-01-02T03:04:05-01:30", "2026-01-02T03:04:05−01:00", "2026-01-02T03:04:05UTC",
          "2026-01-02T03:04:05utc", "2026-01-02T03:04:05", "2026-01-02", "2026-01-02T", "2026-1-2T3:4:5Z",
          " 2026-01-02T03:04:05Z ", "2026-01-02T03:04:05Z x", "2026-13-02T03:04:05Z", "2026-02-30T03:04:05Z",
          "2026-02-29T03:04:05Z", "2024-02-29T03:04:05Z", "2026-01-02T24:00:00Z", "2026-01-02T23:60:00Z",
          "2026-01-02T03:04:05+24:00", "2026-01-02T03:04:05+23:59", "2026-01-02T03:04:05+01:60",
          "2026-01-02T03:04:05+01", "2026-01-02T03:04:05+1:00", "+12026-01-02T03:04:05Z", "-0001-01-02T03:04:05Z",
          "+262142-12-31T23:59:59Z", "+262142-12-31T23:59:59-01:00", "-262143-01-01T00:00:00+01:00",
          "-262143-01-01T00:00:00Z", "+262143-01-01T00:00:00Z", "20260-01-01T00:00:00Z", "2026-01-02T03:04:05.Z",
          "2026-01-02T03:04:05,5Z", "", "tomorrow", "2026-01-02X03:04:05Z", "2026 - 01 - 02T03 : 04 : 05Z",
          "2026-01-02T03:04Z", "2026-01-02T03:04:05.123456789Z", "2026-01-02T03:04:05 Z", "2026-01-02T03:04:05+01:00:00",
          "2026-01-02T03:04:05+01 00", "2026-01-02T03:04:05+01::00", "2026-01-02T03:04:05+", "2026-01-02T03:04:05Zz",
          "99999999999999999999-01-01T00:00:00Z", "+99999999999-01-01T00:00:00Z", "2026-001-02T03:04:05Z",
          "2026-01-02T003:04:05Z", "2026-01-02T03:04:05 Z", "2026-01-02T03:04:05+01:0", "2026-01-02T03:04:05+0a:00",
          "2026-01-02T03:04:05+01:a0", "2026-01-02T03:04:05+01:7a", "2026-01-02T03:04:05.1234567891234567891234Z",
          "1970-01-01T00:00:00Z", "2026-12-31T23:59:59.999999999-23:59", "2026-01-02T03:04:05-00:00"]:
    S("Times", json.dumps({"at": t}))

# ---- from_value ---------------------------------------------------------------------------------
V("Sample", '{"text":5}', '{"b":1,"text":2}', '{"text":"hi","zz":1,"aa":true}', '["hi"]',
  '["hi",null,false,[],null,{},true,null,"x"]', '[]', '{"reply_to":"x","ask":"y"}', '{}', '"x"', 'null', '5',
  '{"text":"hi","reply_to":1.5}', '{"text":"hi","reply_to":18446744073709551615}', '{"text":"hi","at":"nope"}',
  '{"text":"hi","inner":{"b":"x","a":1}}', '{"text":"hi","inner":["x",1,2]}', '{"text":"hi","counts":{"a":-1}}',
  '{"text":"\\u0301"}', '{"text":[1]}', '{"text":{}}', '{"text":true}', '{"text":null}', '{"text":-0.0}')
V("Strict", '{"zeta":1,"alpha":2,"name":"x"}', '{"name":"x"}', '{"n":-1,"name":"x"}', '{"name":"x","n":"5"}',
  '[]', '["x",1,2]')
V("Three", '{"d":1}')
V("Lone", '{"a":1}')
V("Numbers", '{"u8":256}', '{"i64":1.5}', '{"i8":-129}', '{"u64":-1}', '{"f64":1}')
V("One", '[]', '[1,2]', '{"x":1,"y":2}')
V("Times", '{"at":"2026-01-02T03:04:05Z"}', '{"at":"x"}', '{"at":1}')
V("VecI64", '[1,"x"]', '{}')
V("MapValue", '[]', '{"a":[1]}')
V("Value", '{"a":[1,{"b":null}]}')
V("OptI64", 'null', '"x"')

# ---- enums of unit variants -----------------------------------------------------------------------
S("Tagged", '{"kind":"open"}', '{"kind":"weird"}', '{"kind":5}', '{"kind":null}', '{"kind":true}', '{"kind":[]}',
  '{"kind":{"open":null}}', '{"kind": { "closed" : null } }', '{"kind":{"open":5}}', '{"kind":{"open":{}}}',
  '{"kind":{"open":null,"x":1}}', '{"kind":{}}', '{"kind":{5:null}}', '{"kind":{"open" null}}',
  '{"kind":{"open":null', '{"kind":{"open":', '{"kind":{"open"', '{"kind":{', '{"kind":', '{"kind":{"open":nul}}',
  '{"kind":"op\\u0065n"}', '{"kind":{"weird":null}}', '{"kind":"open","pick":"a"}', '{"kind":"open","pick":"c"}',
  '{"kind":"open","pick":{"c":null}}', '{"kind":"open","pick":{"b":null}}', '{"kind":"open","pick":null}',
  '{"kind":"open","pick":7}', '{"kind":' + '{"open":' * 130 + 'null' + '}' * 130 + '}')
V("Tagged", '{"kind":"open"}', '{"kind":"weird"}', '{"kind":5}', '{"kind":null}', '{"kind":[1]}', '{"kind":{"open":null}}',
  '{"kind":{"open":1}}', '{"kind":{"open":{}}}', '{"kind":{}}', '{"kind":{"a":null,"b":null}}',
  '{"kind":"open","pick":"c"}', '{"kind":"open","pick":{"c":1}}', '{"kind":"open","pick":{"b":null}}')
Q("Tagged", "kind=open", "kind=weird", "kind=open&pick=c", "kind=open&pick=b", "pick=a")

# ---- query strings ------------------------------------------------------------------------------
Q("Page", "", "size=10", "size=10&page=2", "size=-1", "size=", "size=abc", "size=+5", "size=1&size=2",
  "page=4294967296", "page=99999999999999999999x", "page=9x9999999999999999999", "n=-129", "n=-128", "n=+", "n=-",
  "n=+-1", "n=--1", "n=1-", "q=a+b%20c%2B", "q=%E2%82", "q=%E2%82%AC", "q=%ZZ", "q=%", "q=%4", "q", "on=true", "on=1",
  "on=", "on=TRUE", "f=1.5", "f=abc", "f=", "f=inf", "f=-inf", "f=NaN", "f=1e5", "f=.5", "f=1.", "f=+1", "f=1e", "f=0x10",
  "f=1_0", "&&size=1&&", "unknown=x&size=1", "size=1=2", "si%7Ae=3", "size=%31", "q=%F0%9F%98", "q=%F0%9F%98%80",
  "q=%C0%AF", "q=%ED%A0%80", "q=%F4%90%80%80", "q=%E0%80%AF", "q=a%FFb%FEc", "q=%F0%90%80", "q=%E1%80%41",
  "at=2026-01-02T03:04:05Z", "at=nope", "at=", "size=1&q=x&size=2", "size= 1", "size=1 ", "size=%2B1",
  "size=18446744073709551615", "size=18446744073709551616", "n=-0", "on=false&on=true", "=x", "=", "q==", "size=0x10")
Q("Route", "", "intent=x", "to=a&to=b", "to=", "to=a&intent=", "intent=x&to=a", "to", "to=a&size=1&to=b")
Q("Plain", "name=x&count=5", "count=5", "name=x&count=x", "name=x&flag=yes", "name=x&tags=a", "name=x&count=",
  "count=x&name=y", "count=x")

# ---- the API's own request types ------------------------------------------------------------
S("PostRequest", "{not json", "", "[]", '{"text": 5}', '{"up_to": "x"}',
  '{"text":"hi","reply_to":1,"ask":true,"client_id":"c","to_person":"p","intent":"i"}', '["hi"]', '"hello"',
  'null', '{"text":"hi","ask":null}', '{"text":"hi","reply_to":"1"}', '{"text":"hi","extra":[1,2]}',
  '{"text": "a\\u0000b"}', '{"text": "fine", "client_id": "c\\u0000"}', '{"text":"hi"} {"text":"ho"}',
  '["hi",null,true,null,null,null]', '["hi",null,true,null,null,null,1]')
S("AckRequest", '{}', '{"up_to":"x"}', '{"up_to":5}', '{"up_to":-1}', '{"up_to":1.0}', '[5]')
S("ClaimRequest", '{}', '{"ttl_seconds":-1}', '{"ttl_seconds":60}', '{"ttl_seconds":4294967296}', '[]', '[null]')
S("DoneRequest", '{}', '{"text":"done"}')
S("CreateChannelRequest", '{"name":"x"}', '{"name":"x","topic":null,"restricted":true}', '{"topic":"t"}',
  '{"name":"x","restricted":"yes"}')
S("UpdateChannelRequest", '{}', '{"topic":"t"}', '{"topic":null}')
S("CreateHookRequest", '{"name":"h"}', '{"name":"h","ask":false}', '{"name":"h","ask":"no"}')
S("CreatePersonRequest", '{"handle":"x","name":"n"}', '{"handle":"x"}', '{"handle":"x","name":"n","email":5}',
  '{"handle":"x","name":"n","partner_org":"acme"}')
S("CreateOwnedAgentRequest", '{"handle":"x"}', '{"handle":"x","scopes":null}', '{"handle":"x","scopes":["read"]}',
  '{"handle":"x","scopes":"read"}', '{"handle":"x","is_default":false,"expires_at":"2026-01-01T00:00:00Z"}',
  '{"handle":"x","expires_at":"2026-01-01"}', '{}')
S("CreateAgentRequest", '{"handle":"x","owner":"y","expires_at":"2026-01-01T00:00:00Z"}',
  '{"handle":"x","owner":"y","expires_at":"soon"}', '{"handle":"x"}', '{"handle":"x","owner":"y","is_default":1}')
S("SetScopesRequest", '{"scopes":["a"]}', '{}', '{"scopes":null}', '{"scopes":[]}')
S("CreateKeyRequest", '{}', '{"label":"l","expires_at":"2026-01-01T00:00:00.5Z"}', '{"expires_at":5}')
S("TakeLeaseRequest", '{"resource":"r"}', '{"resource":"r","note":"n","ttl_seconds":60}', '{}', '{"resource":"r","ttl_seconds":-5}')
S("SetSkillRequest", '{}', '{"about":"a"}', '{"about":null}')
S("UpdateAgentProfileRequest", '{"description":"d"}', '{}')
S("SetDefaultAgentRequest", '{"agent":"a"}', '{}')
S("MergePersonRequest", '{"into":"a"}', '{"into":"a","default_agent":"b"}', '{}')
S("CreateWebhookRequest", '{"url":"x"}', '{"url":"x","allow_untrusted_external":true,"secret":"s","authorization":"a"}', '{}')
S("CreatePartnerRequest", '{"org":"a","name":"b"}', '{"org":"a","name":"b","restricted":false}',
  '{"org":"a","name":"b","allowlist":{"allowed_topics":["x"]}}', '{"org":"a","name":"b","allowlist":{"allowed_topics":5}}',
  '["a","b",null,null]', '["a","b",null,null,false]', '{"org":"a"}')
S("PartnerAllowlist", '{}', '{"allowed_topics":["a"],"allowed_fields":["b"],"allowed_objects":["c"]}', '[]', '{"allowed_fields":null}')
S("UpdatePartnerSideRequest", '{"enabled":true}', '{"enabled":"yes"}', '{}')
S("GateReleaseRequest", '{}', '{"note":"n"}')
S("GateMaskRequest", '{}', '{"text":"t","note":"n"}', '{"text":1}')
S("GateStopRequest", '{}', '{"note":5}')
Q("ReadQuery", "", "limit=-1", "after=abc", "limit=5&after=1&before=2&query=x&author=y", "limit=", "before=1&before=2")
Q("WaitQuery", "", "timeout=soon", "ack=yes", "ack=true&timeout=5&limit=3", "timeout=-1")
Q("StreamQuery", "ack=1", "ack=false")
Q("OpenQuery", "channel=a%00b", "channel=general")
Q("WhoQuery", "skill=printer")
Q("LeasesQuery", "resource=a%2Fb")
Q("AuditQuery", "actor=x")
Q("AdminSessionsQuery", "agent=a&limit=1001", "limit=x")
Q("RouteQuery", "intent=x", "to=a", "to=a&intent=b")
Q("RoutingFeedbackQuery", "limit=1&outcome=all")
Q("GateQueueQuery", "partner=acme&status=all&limit=200", "limit=-200")

json.dump(cases, sys.stdout, ensure_ascii=False)
