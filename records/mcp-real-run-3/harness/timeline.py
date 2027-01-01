#!/usr/bin/env python3
"""timeline.py <events.jsonl> [max chars]    The run in order, one line per thing that happened,
with the bytes of each answer. Then the calls and bytes of each request."""
import json, sys

limit = int(sys.argv[2]) if len(sys.argv) > 2 else 400
n, names, task, count = 0, {}, 0, {}
for line in open(sys.argv[1]):
    r = json.loads(line)
    at, kind, m = r["at"][11:19], r["event"], r.get("message")
    if kind == "client" and isinstance(m, dict) and m.get("method") == "tools/call":
        n += 1
        names[m["id"]] = n
        count[task][0] += 1
        body = f"call {n}: {m['params']['name']} {json.dumps(m['params'].get('arguments', {}), ensure_ascii=False)}"
    elif kind == "server" and isinstance(m, dict) and "content" in m.get("result", {}):
        res = m["result"]
        text = "".join(c.get("text", "") for c in res["content"])
        count[task][1] += len(text.encode())
        body = f"  result {names[m['id']]}{' ERROR' if res.get('isError') else ''} ({len(text.encode())} bytes): " + text
    elif kind in ("client", "server"):
        names = {} if isinstance(m, dict) and m.get("method") == "initialize" else names
        continue
    elif kind == "task":
        task = r["number"]
        count.setdefault(task, [0, 0])
        body = f"\n===== request {task}"
    elif kind == "page":
        body = f"page {r['number']} ({r['mode']}): " + (r.get("error") or f"{r['status']} | {r['page']} | then: {r.get('after', '')}")
    elif kind == "client_asks":
        body = "client asks: " + str(r["request"].get("message")) + " " + str(r["request"].get("url"))
    else:
        body = f"{kind}: " + str(r.get("text") or r.get("change") or r.get("note") or r.get("model"))
    body = body.replace("\n", " ") if kind != "task" else body
    print(at, body[:limit] + ("…" if len(body) > limit else ""))
print("\nrequest  calls  bytes of the answers")
for t, (c, b) in count.items():
    print(f"{t!s:>7}  {c:>5}  {b:>7}")
