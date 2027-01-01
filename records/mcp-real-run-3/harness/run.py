#!/usr/bin/env python3
"""run.py <work dir> <run> [model]

One agent that works with `ubx mcp` in an empty directory. The server and the browser of
the person are in the closed network that up.sh has started for <run>, and the agent
isn't: it needs its model, and has nothing but the tools. This program goes on until it
is told to stop, and say.py hands it what the person says. Everything goes into
<work dir>/runs/<run>/events.jsonl, in order."""
import json, os, queue, re, secrets, subprocess, sys, threading, time, uuid

HERE = os.path.dirname(os.path.abspath(__file__))
WORK, NAME = os.path.abspath(sys.argv[1]), sys.argv[2]
MODEL = sys.argv[3:4]
RUN = f"{WORK}/runs/{NAME}"
STACK, PAGES, HOME, EVENTS = RUN + "/stack", RUN + "/pages", RUN + "/home", RUN + "/events.jsonl"
URL = re.compile(r"http://127\.0\.0\.1:\d+/approve/[\w-]+/[0-9a-f]{64}")
INSIDE = ["nsenter", "-t", open(f"{WORK}/{NAME}.sock.pid").read(), "-U", "-n", "-m", "--preserve-credentials"]
# What the server has in its environment, and nothing of this machine's. The logins are
# made up. There is none for GitHub and none for Datadog.
ENV = {
    "PATH": "/usr/bin:/bin", "HOME": HOME, "USER": "person", "TMPDIR": RUN + "/tmp", "SSL_CERT_FILE": f"{WORK}/{NAME}.sock.ca",
    "UBX_SCHEMA_MIRROR": WORK + "/mirror", "UBX_DYNAMIC_PROVIDER_MIRROR": WORK + "/programs", "UBX_PROVIDER_DYNAMIC_EXACT": "1",
    "AZURE_TENANT_ID": "33333333-3333-3333-3333-333333333333", "AZURE_CLIENT_ID": "44444444-4444-4444-4444-444444444444", "AZURE_CLIENT_SECRET": "made-up-azure-secret",
}


def record(event, **fields):
    row = dict({"at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "event": event}, **fields)
    with open(EVENTS, "a") as f:
        f.write(json.dumps(row, ensure_ascii=False) + "\n")


def setup():
    for d in (STACK, PAGES, HOME + "/.aws", HOME + "/.kube", RUN + "/agent", RUN + "/tmp"):
        os.makedirs(d, exist_ok=True)
    open(HOME + "/.aws/credentials", "w").write("[default]\naws_access_key_id = AKIAMADEUPMADEUP0001\naws_secret_access_key = made-up-aws-secret\n")
    json.dump({"apiVersion": "v1", "kind": "Config", "current-context": "acme", "contexts": [{"name": "acme", "context": {"cluster": "acme", "user": "person"}}],
               "clusters": [{"name": "acme", "cluster": {"server": "https://k8s.acme.example"}}], "users": [{"name": "person", "user": {"token": "made-up-cluster-token"}}]},
              open(HOME + "/.kube/config", "w"))


def connect():
    env = [f"{k}={v}" for k, v in ENV.items()]
    # In a file that only this program reads: env -i takes everything else away.
    server = {"command": "python3", "args": [HERE + "/tap.py", EVENTS, RUN + "/server.log", "--", *INSIDE, "env", "-i", *env,
                                             WORK + "/bin/ubx", "mcp", "--serve", STACK]}
    json.dump({"mcpServers": {"ubx": server}}, open(RUN + "/mcp.json", "w"))


class Person:
    """Opens each link once, in a real browser, and approves what it shows, or declines it."""

    def __init__(self):
        self.seen, self.busy, self.mode = {}, [], "approve"

    def read(self, text):
        for url in URL.findall(text):
            if url not in self.seen:
                self.seen[url] = self.mode
                t = threading.Thread(target=self.open, args=(url, len(self.seen), self.mode))
                t.start()
                self.busy.append(t)

    def open(self, url, n, mode):
        env = {k: os.environ[k] for k in ("PATH", "NODE_PATH", "PLAYWRIGHT_BROWSERS_PATH") if k in os.environ} | {"HOME": RUN + "/tmp"}
        p = subprocess.run([*INSIDE, "env", "-i", *[f"{k}={v}" for k, v in env.items()], "node", HERE + "/person.js", url, mode, f"{PAGES}/{n:02d}"],
                           capture_output=True, text=True)
        out = json.loads(p.stdout) if p.stdout else {"url": url, "mode": mode, "error": p.stderr[-500:]}
        record("page", number=n, **out)

    def wait(self):
        for t in self.busy:
            t.join()
        self.busy = []


class Agent:
    """A headless Claude Code process whose only tools are the ones ubx mcp offers."""

    def __init__(self, person, session=None):
        self.person, self.done = person, set()
        self.session = session or str(uuid.uuid4())
        self.p = subprocess.Popen(
            ["claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", *(["--model", *MODEL] if MODEL else []),
             "--tools", "", "--strict-mcp-config", "--mcp-config", RUN + "/mcp.json", "--setting-sources", "",
             "--allowedTools", "mcp__ubx", "--disable-slash-commands", "--resume" if session else "--session-id", self.session],
            cwd=RUN + "/agent", stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=open(RUN + "/agent.log", "a"), text=True)
        self.lines = queue.Queue()
        threading.Thread(target=lambda: [self.lines.put(l) for l in self.p.stdout], daemon=True).start()

    def ask(self, text):
        record("person", text=text)
        said = []
        msg = {"type": "user", "message": {"role": "user", "content": [{"type": "text", "text": text}]}}
        self.p.stdin.write(json.dumps(msg) + "\n")
        self.p.stdin.flush()
        while True:
            m = json.loads(self.lines.get(timeout=900))
            if m["type"] == "assistant":
                for c in m["message"]["content"]:
                    if c["type"] == "text":
                        record("agent", text=c["text"])
                        said.append(c["text"])
                        self.person.read(c["text"])
            elif m["type"] == "control_request":
                self.asked(m)
            elif m["type"] == "user":
                # An answer of apply that has an outcome: the page's answer has arrived.
                self.done.update(re.findall(r'proposal_hash\\*":\\*"([0-9a-f]{64})\\*",\\*"outcome', json.dumps(m)))
                if "declined" in json.dumps(m):
                    self.done.update(re.findall(r"[0-9a-f]{64}", json.dumps(m)))
            elif m["type"] == "result":
                return "\n".join(said)

    def asked(self, m):
        """apply has the client ask the person to open the page. A headless Claude Code
        hands that question on to the program that runs it. The person says yes."""
        q = m["request"]
        record("client_asks", request=q)
        ok = q.get("subtype") == "elicitation" and q.get("mode") == "url"
        answer = {"subtype": "success", "request_id": m["request_id"], "response": {"action": "accept"}} if ok else \
            {"subtype": "error", "request_id": m["request_id"], "error": "not supported"}
        self.p.stdin.write(json.dumps({"type": "control_response", "response": answer}) + "\n")
        self.p.stdin.flush()
        if ok:
            self.person.read(q["url"])

    def untold(self):
        """The links that the person has answered and that the agent has not acted on."""
        self.person.wait()
        return [u for u in self.person.seen if u[-64:] not in self.done]

    def stop(self):
        self.p.stdin.close()
        self.p.wait(60)


def main():
    setup()
    connect()
    record("begins", model="the smaller one" if MODEL else "the larger one")
    person = Person()
    agent = Agent(person)
    os.path.exists(RUN + "/say") or os.mkfifo(RUN + "/say")
    while True:
        job = json.load(open(RUN + "/say"))
        if job.get("stop"):
            break
        if "number" in job:
            record("task", number=job["number"])
        if "by_hand" in job:
            for change in job["by_hand"]:
                p = subprocess.run(["curl", "-sS", "--unix-socket", f"{WORK}/{NAME}.sock", "http://x/by-hand", "-d", json.dumps(change)], capture_output=True, text=True)
                record("by_hand", change=change, answer=p.stdout.strip())
        if "secrets" in job:  # the person puts a value there and starts the client again, with the same talk
            agent.stop()
            for name in job["secrets"]:
                ENV[name] = secrets.token_urlsafe(18)
                open(RUN + "/values", "a").write(ENV[name] + "\n")
            connect()
            record("restart", note="a value for " + ", ".join(job["secrets"]) + " in the environment of the server, and the client started again")
            done, agent = agent.done, Agent(person, agent.session)
            agent.done = done
        person.mode = job.get("mode", "approve")
        said = agent.ask(job["text"]) if "text" in job else ""
        for _ in range(4):
            links = agent.untold()
            if not links:
                break
            agent.done.update(u[-64:] for u in links)
            what = "approved" if person.mode == "approve" else "declined"
            said = agent.ask(f"I opened the page and {what} it." if len(links) == 1 else f"I opened the pages and {what} them.")
        open(RUN + "/answer", "w").write(said + "\n")
    agent.stop()


main()
