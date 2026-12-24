"""Run actual Vulpine commands against an isolated Git fixture, local model and test-only bot."""
import contextlib
import http.server
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parent
OFFLINE = dict(os.environ, GOPROXY="off", GOWORK="off", GOTOOLCHAIN="local")
LOOPBACK = "127.0.0.1"
TIMEOUT = 45


def run(*cmd, cwd, env, stdin=None):
    p = subprocess.run(cmd, cwd=cwd, env=env, input=stdin, text=True,
                       timeout=480, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    if p.returncode:
        raise RuntimeError(f"{cmd} failed\n{p.stdout}")
    return p.stdout


class LocalModel(http.server.BaseHTTPRequestHandler):
    calls = []
    errors = []

    def log_message(self, *_args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        messages = body["messages"]
        last = messages[-1]
        user = next(m for m in reversed(messages) if m["role"] == "user")
        prompt = str(user["content"])
        self.calls.append(prompt)
        delta = {"role": "assistant", "content": "offline-ok"}
        finish = "stop"
        if "approve-marker" in prompt and last["role"] == "user":
            cmd = {"command": "echo approved > result.txt"}
            delta = {"role": "assistant", "tool_calls": [{
                "index": 0, "id": "call-write", "type": "function",
                "function": {"name": "bash", "arguments": json.dumps(cmd)}}]}
            finish = "tool_calls"
        elif "question-marker" in prompt and last["role"] == "user":
            question = {"questions": [{"question": "choose", "options": [
                {"label": "sms"}, {"label": "email"}]}]}
            delta = {"role": "assistant", "tool_calls": [{
                "index": 0, "id": "call-ask", "type": "function",
                "function": {"name": "ask_user_question", "arguments": json.dumps(question)}}]}
            finish = "tool_calls"
        elif "question-marker" in prompt and "verified-answer" not in str(last):
            self.errors.append("missing answer")
        elif "local-marker" in prompt:
            delta["content"] = "local-response"
        elif "return-marker" in prompt and "local-response" not in str(messages):
            self.errors.append("local context lost")
        elif "parallel-marker" in prompt and "approve-marker" in str(messages):
            self.errors.append("context crossed features")
        response = {"choices": [{"index": 0, "finish_reason": finish}]}
        if body.get("stream"):
            response["choices"][0]["delta"] = delta
            payload = "data: " + json.dumps(response) + "\n\ndata: [DONE]\n\n"
            content = "text/event-stream"
        else:
            response["choices"][0]["message"] = delta
            payload = json.dumps(response)
            content = "application/json"
        self.send_response(200)
        self.send_header("Content-Type", content)
        self.end_headers()
        self.wfile.write(payload.encode())


def project(path, env):
    path.mkdir()
    run("git", "init", "--quiet", cwd=path, env=env)
    run("git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
        "commit", "--quiet", "--allow-empty", "-m", "Offline test baseline",
        cwd=path, env=env)
    (path / "untracked").write_text("must not be copied")
    return {"root": str(path)}


def build_fixture(dist, suffix):
    dist.mkdir()
    binary = "bot" + suffix
    run("go", "build", "-tags", "fixture", "-o", dist / binary, ".", cwd=ROOT, env=OFFLINE)
    manifest = (ROOT / "vulpine-package.json").read_bytes()
    if suffix:
        data = json.loads(manifest)
        data["service"]["command"][0] = "./" + binary
        manifest = json.dumps(data).encode()
    (dist / "vulpine-package.json").write_bytes(manifest)


class Deployment:
    def __init__(self, directory, host, listener, model_addr):
        self.home = directory
        suffix = run("go", "env", "GOEXE", cwd=ROOT, env=OFFLINE).strip()
        self.cli = directory / ("vulpine" + suffix)
        self.projects = directory / "client"
        self.env = {
            "PATH": os.environ["PATH"], "HOME": str(directory),
            "GIT_CONFIG_NOSYSTEM": "1", "FEISHU_APP_ID": "offline",
            "FEISHU_APP_SECRET": "offline-dummy-secret",
            "VULPINE_LLM_PROTOCOL": "openai", "VULPINE_LLM_MODEL": "local-model",
            "VULPINE_LLM_AUTH": "none",
            "VULPINE_LLM_BASE_URL": f"http://{LOOPBACK}:{model_addr}/v1",
        }
        self.listener = listener
        self.config = directory / ".vulpine" / "services" / "feishu"
        self.config.mkdir(mode=0o700, parents=True)
        settings = json.loads((ROOT / "host.example.json").read_text())
        for name, cfg in settings["projects"].items():
            cfg.update(project(directory / name, self.env))
        (self.config / "host.json").write_text(json.dumps(settings))
        channel = {"fixture": f"{LOOPBACK}:{listener.getsockname()[1]}",
                   "groups": {"oc1": "client", "oc2": "server"},
                   "users": {"client": ["ou1", "ou2"], "server": ["ou1"]}}
        (self.config / "channel.json").write_text(json.dumps(channel))
        dist = directory / "dist"
        build_fixture(dist, suffix)
        run("go", "build", "-o", self.cli, "./cmd/vulpine", cwd=host, env=OFFLINE)
        run(self.cli, "package", "install", "--scope", "user", "--path", dist,
            cwd=self.projects, env=self.env)
        assert "feishu" in run(self.cli, "package", "list", cwd=self.projects, env=self.env)
        print("Installed independent package without a live connection.", flush=True)

    @contextlib.contextmanager
    def start(self):
        p = subprocess.Popen([self.cli, "service", "start", "feishu"], cwd=self.projects,
                             env=self.env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                             stdin=subprocess.DEVNULL, text=True)
        try:
            self.listener.settimeout(0.3)
            end = time.monotonic() + TIMEOUT
            while p.poll() is None and time.monotonic() < end:
                try:
                    self.conn, _ = self.listener.accept()
                    break
                except socket.timeout:
                    continue
            else:
                raise RuntimeError("fixture did not connect")
            self.conn.settimeout(TIMEOUT)
            self.events = self.conn.makefile("rb")
            yield
        finally:
            if p.poll() is None:
                p.terminate()
            try:
                stdout = p.communicate(timeout=TIMEOUT)[0]
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait()
                raise
            if hasattr(self, "events"):
                self.events.close()
                self.conn.close()
            assert self.env["FEISHU_APP_SECRET"] not in stdout
            if p.returncode or "已连接" not in stdout:
                raise RuntimeError(f"service exited {p.returncode}\n{stdout}")

    def send(self, identity, text="", chat="oc1", user="ou1", **extra):
        group = chat.startswith("oc")
        data = dict(id=identity, user=user, chat=chat, text=text, group=group, mention=group)
        data.update(extra)
        self.conn.sendall((json.dumps(data)+"\n").encode())

    def wait(self, kind=None, text="", **fields):
        end = time.monotonic() + TIMEOUT
        while time.monotonic() < end:
            row = self.events.readline()
            if not row:
                raise EOFError("unexpected bot exit")
            event = json.loads(row)
            visible = event.get("text", "")
            assert "local-response" not in visible
            print(event["kind"], visible[:125].replace("\n", " "), flush=True)
            if event["kind"] == "result" and event.get("state") == "failed":
                raise AssertionError(visible)
            if ((kind is None or event["kind"] == kind) and text in visible and
                    all(event.get(k) == v for k, v in fields.items())):
                return event
        raise TimeoutError((kind, text, fields))

    def transfer(self, session):
        listing = run(self.cli, "service", "sessions", cwd=self.projects, env=self.env, stdin="")
        assert session in listing
        local = subprocess.Popen([self.cli, "service", "takeover", session], cwd=self.projects,
                                 env=self.env, text=True, stdin=subprocess.PIPE,
                                 stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        try:
            self.wait("notice", "已由本地接管", session=session)
            self.send("paused", "must-not-run", reply="approve")
            self.wait("notice", "暂不接收", session=session)
            output, _ = local.communicate("local-marker\n/handoff\nyes\n", timeout=TIMEOUT)
            assert not local.returncode and "已交还" in output and "local-response" in output, output
            assert "offline-ok" in output, output
            self.wait("notice", "已恢复", session=session)
        finally:
            if local.poll() is None:
                local.kill()
                local.wait()


def exercise(d):
    with d.start():
        d.send("ignored", "ignored-marker", mention=False)
        d.send("unknown", "/whoami", user="unknown")
        d.wait("notice", "oc1")
        d.send("forbidden", "forbidden-marker", user="unknown")
        d.wait("notice", "无权")
        d.send("direct", "unsent-marker", chat="dm")
        picker = d.wait("projects", chat="dm")
        d.send("choose", "server", chat="dm", card=picker["id"], action="project")
        d.wait("notice", "server", chat="dm")
        d.send("private", "private-marker", chat="dm")
        d.wait("result", "offline-ok", chat="dm", project="server")
        d.send("new1", "/new login", thread="login-topic")
        first = d.wait("notice", "login")["session"]
        d.send("new2", "/new payment")
        second = d.wait("notice", "payment")["session"]
        assert first != second
        d.send("list", "/session", thread="picker-topic")
        d.wait("sessions", reply="list")
        d.send("list", "/session", thread="picker-topic")
        d.send("switch", "/session payment")
        d.wait("notice", "payment", reply="switch")
        d.send("after-list", "after-list-marker", thread="picker-topic")
        d.wait("result", "offline-ok", session=second, reply="after-list")
        d.send("approve", "approve-marker", reply="new1")
        approval = d.wait("approval", session=first)
        d.send("unrelated", card=approval["id"], action="allow", user="ou2")
        d.wait("notice", "仅任务发起人")
        d.send("parallel", "parallel-marker")
        d.wait("result", "offline-ok", session=second)
        directory = next(d.config.glob(f"app-*/worktrees/{first}"))
        assert not (directory / "result.txt").exists()
        d.send("approve-once", card=approval["id"], action="allow")
        d.wait("result", "offline-ok", session=first)
        assert (directory / "result.txt").read_text().strip() == "approved"
        assert not (directory / "untracked").exists()
        assert not (d.projects / "result.txt").exists()
        assert not (directory.parent / second / "result.txt").exists()
        d.send("question", "question-marker", reply="new2")
        question = d.wait("question", session=second)
        d.send("answer", "verified-answer", card=question["id"], action="answer")
        d.wait("result", "offline-ok", session=second)
        d.transfer(first)
        d.send("returned", "return-marker", reply="approve")
        d.wait("result", "offline-ok", session=first)
    # Simulate losing the first command response between the two durable writes.
    adapter = d.config / "channel-state.json"
    saved = json.loads(adapter.read_bytes())
    assert saved["Links"].pop("new1")["Session"] == first
    assert saved["Links"].pop("thread:login-topic")["Session"] == first
    assert saved["Links"].pop("new2")["Session"] == second
    saved.setdefault("Topics", {})["new1"] = {"Chat": "oc1", "Thread": "login-topic", "Order": 1}
    saved["Topics"]["new2"] = {"Chat": "oc1", "Thread": "", "Order": 2}
    adapter.write_text(json.dumps(saved))
    with d.start():
        d.send("topic-resume", "topic-recovery-marker", thread="login-topic")
        d.wait("result", "offline-ok", session=first, reply="topic-resume")
        d.send("new2", "/new payment")
        d.send("direct-resume", "direct-recovery-marker", user="ou2", reply="new2")
        d.wait("result", "offline-ok", session=second, reply="direct-resume")
        d.send("returned", "duplicate-marker", reply="approve")
        d.send("resume", "restart-marker", reply="approve")
        d.wait("result", "offline-ok", session=first, reply="resume")
        d.send("private-again", "private-resume-marker", chat="dm")
        d.wait("result", "offline-ok", chat="dm", project="server")
    channel = d.config / "channel.json"
    original = channel.read_text()
    revoked = json.loads(original)
    revoked["users"] = {}
    channel.write_text(json.dumps(revoked))
    calls_before_revocation = len(LocalModel.calls)
    with d.start():
        d.send("revoked", "revoked-marker", chat="dm")
        denied = d.wait(chat="dm", reply="revoked")
        assert denied["kind"] == "notice" and "无权" in denied["text"], denied
        assert not denied.get("task")
    assert len(LocalModel.calls) == calls_before_revocation
    channel.write_text(original)
    with d.start():
        d.send("restored", "restored-marker", chat="dm")
        picker = d.wait(chat="dm", reply="restored")
        assert picker["kind"] == "projects", picker
        assert set(picker["options"]) == {"client", "server"} and not picker.get("task")
        d.send("reselect", "server", chat="dm", card=picker["id"], action="project")
        d.wait("notice", "server", chat="dm")
        assert len(LocalModel.calls) == calls_before_revocation
        d.send("resend", "restored-marker", chat="dm")
        d.wait("result", "offline-ok", chat="dm", project="server", reply="resend")
    assert sum("restored-marker" in s for s in LocalModel.calls) == 1
    assert not LocalModel.errors, LocalModel.errors
    for marker in ["forbidden-marker", "duplicate-marker", "ignored-marker",
                   "unsent-marker", "must-not-run", "revoked-marker"]:
        assert not any(marker in s for s in LocalModel.calls), marker


def main():
    host = Path(sys.argv[1]).resolve(strict=True)
    with tempfile.TemporaryDirectory(dir=ROOT) as tmp, \
            socket.socket() as listener, \
            http.server.ThreadingHTTPServer((LOOPBACK, 0), LocalModel) as model:
        listener.bind((LOOPBACK, 0))
        listener.listen(1)
        threading.Thread(target=model.serve_forever, daemon=True).start()
        try:
            d = Deployment(Path(tmp), host, listener, model.server_port)
            exercise(d)
        finally:
            model.shutdown()
    print("Offline install, routing, parallel worktrees, decisions, takeover and restart passed.")


if __name__ == "__main__":
    main()
