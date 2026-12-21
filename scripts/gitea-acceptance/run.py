"""Exercise a released MCP server against real HTTPS and SSH Gitea remotes."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import secrets
import ssl
import subprocess
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import URLError
from urllib.request import HTTPSHandler, ProxyHandler, Request, build_opener

if not __debug__:
    raise RuntimeError("Assertions are required for acceptance")

STATE = Path(os.environ["KB_GITEA_FIXTURE_DIR"])
API = "https://127.0.0.1:3000/api/v1"
MCP = "http://127.0.0.1:8000/mcp"
REPOS = ("https-handbook", "ssh-handbook")
PATH = "docs/guide.md"
INITIAL = "# Calibration\n\nThe calibration target is seven divisions.\n"
UPDATED = INITIAL.replace("seven", "nine")


def prepare():
    os.umask(0o077)
    STATE.mkdir(parents=True, exist_ok=True)
    if any(STATE.iterdir()):
        raise RuntimeError("Fixture directory must be empty")
    for name in ("admin-password", "mcp-key", "pg-password"):
        (STATE / name).write_text("Aa9" + secrets.token_hex(24))
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                    "-days", "1", "-subj", "/CN=fixture", "-addext",
                    "subjectAltName=IP:127.0.0.1", "-keyout", str(STATE / "key.pem"),
                    "-out", str(STATE / "cert.pem")], check=True, stderr=subprocess.DEVNULL)
    subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "",
                    "-f", str(STATE / "client-key")], check=True)
    urls = ("https://127.0.0.1:3000", "ssh://git@127.0.0.1:2222")
    repos = [dict(name=name, url=url + "/fixture-admin/handbook.git", source_type="git",
                  branch="main", path="docs", extensions=[".md"], interval="10s")
             for name, url in zip(REPOS, urls)]
    # The same Git tree should allow independent classification per source.
    repos[0]["corpus_roots"] = {"research": "docs/lab", "archive": "docs/past"}
    repos[1]["corpus_roots"] = {"research": "docs/past", "archive": "docs/lab"}
    (STATE / "repos.json").write_text(json.dumps(repos))
    (STATE / "prepared").touch()


class Embedder(BaseHTTPRequestHandler):
    def respond(self, value):
        data = json.dumps(value).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self.respond({})

    def do_POST(self):
        if self.path != "/api/embed":
            self.send_error(404)
            return
        inputs = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["input"]
        self.respond({"embeddings": [[1, 0, 0, 0] for _ in inputs]})

    def log_message(self, *_):
        pass


def until(label, probe, timeout=120):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            value = probe()
            if value:
                return value
        except (URLError, TimeoutError, ConnectionError) as exc:
            last = exc
        time.sleep(1)
    raise RuntimeError(f"Timed out waiting for {label} ({last})")


def exercise(report):
    server = ThreadingHTTPServer(("127.0.0.1", 11434), Embedder)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    opener = build_opener(ProxyHandler({}), HTTPSHandler(context=ssl.create_default_context(
        cafile=str(STATE / "cert.pem"))))
    auth = base64.b64encode(("fixture-admin:" + (STATE / "admin-password").read_text()).encode()).decode()

    def request(url, method="GET", body=None, headers=None):
        req = Request(url, method=method, headers={"Content-Type": "application/json", **(headers or {})},
                      data=json.dumps(body).encode() if body is not None else None)
        with opener.open(req, timeout=15) as response:
            raw = response.read()
            if "text/event-stream" in response.headers.get("Content-Type", ""):
                raw = next(line[6:] for line in raw.splitlines() if line.startswith(b"data: "))
            return json.loads(raw) if raw else {}, response.headers

    def gitea(path, method="GET", body=None):
        return request(API + path, method, body, {"Authorization": "Basic " + auth})[0]

    version = until("Gitea HTTPS", lambda: request(API + "/version")[0])["version"]
    (STATE / "gitea-ready").touch()
    until("fixture user and SSH host key", (STATE / "admin-ready").exists)
    gitea("/user/repos", "POST", {"name": "handbook", "auto_init": True,
                                 "default_branch": "main", "private": False})
    key = gitea("/repos/fixture-admin/handbook/keys", "POST", {"title": "acceptance", "read_only": True,
                "key": (STATE / "client-key.pub").read_text().strip()})
    assert key["read_only"] is True

    def commit(path, method, content=None, previous=None):
        payload = {"branch": "main", "message": f"{method} {path}"}
        if previous:
            payload["sha"] = previous
        if content is not None:
            payload["content"] = base64.b64encode(content.encode()).decode()
        result = gitea("/repos/fixture-admin/handbook/contents/" + path, method, payload)
        if content is not None:
            body = content.encode()
            blob = hashlib.sha1(f"blob {len(body)}\0".encode() + body).hexdigest()
            assert result["content"]["sha"] == blob, "Gitea returned a different Git blob"
            return blob

    commit("docs/anchor.md", "POST", "# Anchor\n\nA permanent document.\n")
    for folder in ("lab", "past"):
        commit(f"docs/{folder}/note.md", "POST", f"# Calibration study\n\nCalibration from {folder}.\n")
    original = commit(PATH, "POST", INITIAL)
    (STATE / "repo-ready").touch()
    headers = {"X-Api-Key": (STATE / "mcp-key").read_text(), "Accept": "application/json, text/event-stream"}
    counter = 0

    def rpc(method, params, notification=False):
        nonlocal counter
        counter += 1
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        if not notification:
            msg["id"] = counter
        data, received = request(MCP, "POST", msg, headers)
        if received.get("Mcp-Session-Id"):
            headers["Mcp-Session-Id"] = received["Mcp-Session-Id"]
        if not notification:
            if "error" in data:
                raise RuntimeError(f"{method}: {data['error']}")
            return data["result"]

    hello = until("MCP initialize", lambda: rpc("initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
          "clientInfo": {"name": "gitea-acceptance", "version": "1"}}))
    assert hello["serverInfo"]["name"] == "vedasila", hello["serverInfo"]
    rpc("notifications/initialized", {}, True)
    names = {t["name"] for t in rpc("tools/list", {})["tools"]}
    assert {"search_documents", "get_document", "read_section"} <= names
    assert not names.intersection({"create_document", "update_document", "delete_document", "patch_section", "insert_section", "index_documents", "clear_index"})

    def tool(name, arguments):
        return rpc("tools/call", {"name": name, "arguments": arguments})

    def references(repo, name="search_documents"):
        result = tool(name, {"query": "calibration", "repo": repo, "mode": "fast", "k": 5})
        assert not result.get("isError"), result["content"]
        payload = result.get("structuredContent") or {}
        assert payload.get("retrieval_mode") != "fts_only"
        rows = payload.get("results") or []
        for row in rows:
            assert row["repo"] == repo and row["path"] == "docs/" + row["filename"]
            assert row["read_section"]["filename"] == row["path"] and row["read_section"]["root"] is True
        return [r["read_section"] for r in rows]

    def pins(blob):
        selected = {}
        for repo in REPOS:
            def match():
                return next((ref for ref in references(repo) if ref.get("filename") == PATH
                             and ref.get("repo") == repo and ref.get("root") is True
                             and ref.get("expected_revision") == blob), None)
            selected[repo] = until(f"{repo} revision {blob}", match)
        return selected

    def read_back(refs, body):
        for repo, ref in refs.items():
            result = tool("read_section", ref)
            assert not result.get("isError") and result["content"][0]["text"].strip().endswith(body.strip()), repo

    def live(repo):
        return tool("get_document", {"repo": repo, "filename": "guide.md"})

    def check_live(body, blob):
        for repo in REPOS:
            value = live(repo)
            assert not value.get("isError")
            title, content = value["content"][0]["text"].split("\n---\n", 1)
            assert blob in title and content == body, repo

    old = pins(original)
    for repo, research, archive in zip(REPOS, ("lab", "past"), ("past", "lab")):
        def paths_for(name):
            return {ref["filename"] for ref in references(repo, name)}
        special = {f"docs/{research}/note.md", f"docs/{archive}/note.md"}
        assert not paths_for("search_documents").intersection(special), repo
        assert paths_for("search_research") == {f"docs/{research}/note.md"}, repo
        assert paths_for("search_archive") == {f"docs/{archive}/note.md"}, repo
        assert special <= paths_for("search_all"), repo
    check_live(INITIAL, original)
    read_back(old, INITIAL)
    current = commit(PATH, "PUT", UPDATED, original)
    new = pins(current)
    check_live(UPDATED, current)
    read_back(new, UPDATED)
    read_back(old, INITIAL)
    commit(PATH, "DELETE", previous=current)
    for repo in REPOS:
        def deleted():
            paths = {ref["filename"] for ref in references(repo)}
            listing = tool("list_documents", {"repo": repo})
            assert not listing.get("isError")
            listed = listing["content"][0]["text"].splitlines()
            expected = {"- docs/anchor.md", "- docs/lab/note.md", "- docs/past/note.md"}
            if PATH in paths or "docs/anchor.md" not in paths or set(listed) != expected:
                return False
            value = live(repo)
            return value.get("isError") and "no published Git revision" in value["content"][0]["text"]
        until(f"{repo} deletion", deleted)
    read_back(old, INITIAL)
    read_back(new, UPDATED)
    result = dict(gitea_version=version, transports=["https", "ssh"], image=os.environ["KB_ACCEPTANCE_IMAGE"],
                  created_blob=original, updated_blob=current, deleted_from_live_reads=True,
                  independent_corpus_roots=True, both_historical_pins_read_after_delete=True)
    print(json.dumps(result), flush=True)
    if report:
        Path(report).write_text(json.dumps(result, indent=2) + "\n")
    server.shutdown()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("phase", choices=["prepare", "exercise", "run"])
    parser.add_argument("--report")
    args = parser.parse_args()
    if args.phase in ("prepare", "run"):
        prepare()
    if args.phase in ("exercise", "run"):
        exercise(args.report)
