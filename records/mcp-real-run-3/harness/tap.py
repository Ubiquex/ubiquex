#!/usr/bin/env python3
"""tap.py <events.jsonl> <stderr.log> -- <command...>

Stands between an MCP client and a stdio server. Forwards every line as it is
and appends it to the events file. Changes nothing and answers nothing."""
import json, subprocess, sys, threading, time

events, errlog = sys.argv[1], sys.argv[2]
cmd = sys.argv[sys.argv.index("--") + 1:]
lock = threading.Lock()


def log(kind, line):
    try:
        msg = json.loads(line)
    except ValueError:
        msg = line
    row = {"at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "event": kind, "message": msg}
    with lock, open(events, "a") as f:
        f.write(json.dumps(row, ensure_ascii=False) + "\n")


server = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=open(errlog, "a"), text=True, bufsize=1)


def back():
    for line in server.stdout:
        log("server", line.strip())
        sys.stdout.write(line)
        sys.stdout.flush()


t = threading.Thread(target=back)
t.start()
for line in sys.stdin:
    log("client", line.strip())
    server.stdin.write(line)
    server.stdin.flush()
server.stdin.close()
t.join()
sys.exit(server.wait())
