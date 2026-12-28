"""Exercise a released MCP server against real HTTPS and SSH Gitea remotes."""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import ssl
import subprocess
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import HTTPError, URLError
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
WRITE_TOOLS = {"create_document", "update_document", "delete_document", "patch_section", "insert_section"}
AUTHOR = ("Acceptance Bot", "bot@example.org")
# Once, when the driver names a branch: move main to it before the push that is
# being received updates main, as another writer would in between.
RACE_HOOK = """#!/bin/sh
race=/state/gitea-log/race
[ -f "$race" ] || exit 0
branch=$(cat "$race")
rm "$race"
env -u GIT_QUARANTINE_PATH git update-ref refs/heads/main "refs/heads/$branch"
"""
# One line of the Gitea request log per push attempt. Over HTTPS Git first asks
# without credentials; that 401 is part of the same attempt.
PUSH_REQUESTS = {
    "https": re.compile(r"router: completed GET /fixture-admin/handbook\.git/info/refs\?service=git-receive-pack "
                        r"for \S+ (?!401 )\d{3} "),
    "ssh": re.compile(r"router: completed GET /api/internal/serv/command/\d+/fixture-admin/handbook"
                      r"\?mode=2&verb=git-receive-pack "),
}


def blob_id(content):
    body = content.encode()
    return hashlib.sha1(f"blob {len(body)}\0".encode() + body).hexdigest()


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


def live_document(tool, repo, name):
    value = tool("get_document", {"repo": repo, "filename": name})
    assert not value.get("isError"), value["content"]
    return value["content"][0]["text"].split("\n---\n", 1)[0]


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
    def deploy_key(read_only):
        key = gitea("/repos/fixture-admin/handbook/keys", "POST", {"title": "acceptance", "read_only": read_only,
                    "key": (STATE / "client-key.pub").read_text().strip()})
        assert key["read_only"] is read_only
        return key["id"]

    def token(name, scope):
        value = gitea("/users/fixture-admin/tokens", "POST", {"name": name, "scopes": [scope]})["sha1"]
        credential = STATE / "app-git-credential"
        # The application runs unprivileged and only reads the file.
        credential.write_text(f"username=fixture-admin\npassword={value}\n")
        os.chown(credential, 0, 10001)
        credential.chmod(0o440)
        return value

    key_id = deploy_key(read_only=False)
    tokens = [token("acceptance-write", "write:repository")]

    def commit(path, method, content=None, previous=None):
        payload = {"branch": "main", "message": f"{method} {path}"}
        if previous:
            payload["sha"] = previous
        if content is not None:
            payload["content"] = base64.b64encode(content.encode()).decode()
        result = gitea("/repos/fixture-admin/handbook/contents/" + path, method, payload)
        if content is not None:
            blob = blob_id(content)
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
    assert WRITE_TOOLS <= names
    assert not names.intersection({"index_documents", "clear_index"})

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

    def refused(refs):
        # A reference to an earlier version must fail without returning any text.
        for repo, ref in refs.items():
            result = tool("read_section", ref)
            text = result["content"][0]["text"]
            assert result.get("isError") and "stale reference" in text, (repo, text)
            assert "calibration target" not in text, (repo, text)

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
    # Both clones are removed; polling alone has to bring them back.
    (STATE / "drop-clones").touch()
    restored = STATE / "clones" / "restored"
    until("restored clones", restored.exists, timeout=90)
    seconds = int(restored.read_text())
    # One poll interval, plus the clone itself and one second of rounding.
    assert seconds <= 15, f"clones restored only after {seconds}s with a 10s interval"
    check_live(INITIAL, original)
    read_back(old, INITIAL)
    current = commit(PATH, "PUT", UPDATED, original)
    new = pins(current)
    check_live(UPDATED, current)
    read_back(new, UPDATED)
    refused(old)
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
            return value.get("isError") and "not found in the Git source" in value["content"][0]["text"]
        until(f"{repo} deletion", deleted)
    refused(old)
    refused(new)

    def head():
        return gitea("/repos/fixture-admin/handbook/branches/main")["commit"]["id"]

    def stored(path):
        try:
            return gitea("/repos/fixture-admin/handbook/contents/" + path)["sha"]
        except HTTPError as exc:
            assert exc.code == 404, exc
            return None

    def pushes(transport):
        log = (STATE / "gitea-log" / "gitea.log").read_text(errors="replace")
        return len(PUSH_REQUESTS[transport].findall(log))

    def pushed_once(name, arguments, call):
        transport = arguments["repo"].split("-")[0]
        before = pushes(transport)
        value = call()
        until(f"{transport} push of {name} in the Gitea log", lambda: pushes(transport) > before, timeout=15)
        time.sleep(1)  # a repeated push would be logged by now
        attempts = pushes(transport) - before
        assert attempts == 1, f"{name} over {transport}: {attempts} push attempts, want 1"
        return value

    def written(name, arguments, status):
        before = head()
        value = pushed_once(name, arguments, lambda: tool(name, arguments))
        text = value["content"][0]["text"]
        assert not value.get("isError"), text
        out = json.loads(text)
        assert out["status"] == status and out["commit"] == head(), out
        commit = gitea("/repos/fixture-admin/handbook/git/commits/" + out["commit"])
        author = commit["commit"]["author"]
        assert (author["name"], author["email"]) == AUTHOR, author
        assert commit["commit"]["message"].rstrip().endswith("\n\nmcp-actor: legacy-api-key"), commit["commit"]["message"]
        assert [parent["sha"] for parent in commit["parents"]] == [before], "history was rewritten"
        return out

    def rejected(name, arguments, *expected):
        before = head()
        value = tool(name, arguments)
        text = value["content"][0]["text"]
        assert value.get("isError"), text
        for part in expected:
            assert part in text, (part, text)
        assert head() == before, (name, text)
        return text

    def indexed(repo, path, blob):
        until(f"{repo} index of {path}", lambda: any(
            ref["filename"] == path and ref["expected_revision"] == blob for ref in references(repo)))

    for repo, transport in zip(REPOS, ("https", "ssh")):
        name, path = f"written-{transport}.md", f"docs/written-{transport}.md"
        first = f"# Calibration log {transport}\n\nCalibration entry one.\n"
        second = first.replace("one", "two")
        change = {"repo": repo, "path": name, "commit_message": "Record " + transport}
        out = written("create_document", dict(change, content=first), "created")
        assert out["revision"] == blob_id(first) == stored(path)
        header = live_document(tool, repo, name)
        assert blob_id(first) in header, header
        indexed(repo, path, blob_id(first))
        rejected("create_document", dict(change, content=second), "already exists")
        rejected("update_document", dict(change, content=second, expected_revision=blob_id(second)), blob_id(first))
        out = written("update_document", dict(change, content=second, expected_revision=blob_id(first)), "updated")
        assert out["revision"] == blob_id(second) == stored(path)
        indexed(repo, path, blob_id(second))
        # Another writer changes the file after the agent read it.
        theirs = second.replace("two", "from elsewhere")
        commit(path, "PUT", theirs, blob_id(second))
        rejected("update_document", dict(change, content=first, expected_revision=blob_id(second)), blob_id(theirs))
        rejected("delete_document", dict(change, expected_revision=blob_id(second)), blob_id(theirs))
        assert stored(path) == blob_id(theirs)
        written("delete_document", dict(change, expected_revision=blob_id(theirs)), "deleted")
        assert stored(path) is None

    gitea("/repos/fixture-admin/handbook/hooks/git/pre-receive", "PATCH", {"content": RACE_HOOK})

    def raced(name, arguments, status, theirs, expected):
        """Edit a section while another writer changes another one during the push."""
        transport = arguments["repo"].split("-")[0]
        path = "docs/" + arguments["filename"]
        branch = f"race-{transport}-{name}"
        gitea("/repos/fixture-admin/handbook/contents/" + path, "PUT", {
            "branch": "main", "new_branch": branch, "message": "Change the notes", "sha": stored(path),
            "content": base64.b64encode(theirs.encode()).decode()})
        foreign = gitea("/repos/fixture-admin/handbook/branches/" + branch)["commit"]["id"]
        before = pushes(transport)
        race = STATE / "gitea-log" / "race"
        race.write_text(branch)
        value = tool(name, arguments)
        text = value["content"][0]["text"]
        assert not value.get("isError"), text
        out = json.loads(text)
        assert not race.exists(), "the branch was not moved during the push"
        assert out["status"] == status and out["commit"] == head(), out
        assert out["revision"] == blob_id(expected) == stored(path), (name, transport, live_document(tool, arguments["repo"], arguments["filename"]))
        commit = gitea("/repos/fixture-admin/handbook/git/commits/" + out["commit"])
        assert [parent["sha"] for parent in commit["parents"]] == [foreign], "the other commit is not the parent"
        author = commit["commit"]["author"]
        assert (author["name"], author["email"]) == AUTHOR, author
        assert commit["commit"]["message"].rstrip().endswith("\n\nmcp-actor: legacy-api-key"), commit["commit"]["message"]
        until(f"{transport} push of {name} in the Gitea log", lambda: pushes(transport) - before >= 2, timeout=15)
        time.sleep(1)  # a third push would be logged by now
        assert pushes(transport) - before == 2, f"{name} over {transport}: {pushes(transport) - before} push attempts, want 2"
        indexed(arguments["repo"], path, blob_id(expected))

    for repo, transport in zip(REPOS, ("https", "ssh")):
        name, path = f"sections-{transport}.md", f"docs/sections-{transport}.md"
        first = (f"# Calibration sections {transport}\n\n## Entry\n\nCalibration entry one.\n\n"
                 "## Notes\n\nCalibration note one.\n")
        written("create_document", {"repo": repo, "path": name, "content": first, "commit_message": "Start"}, "created")
        top = f"# Calibration sections {transport}"
        section = {"repo": repo, "filename": name, "heading_path": top + " / ## Entry"}

        theirs = first.replace("note one", "note two")
        patched = theirs.replace("entry one", "entry revised")
        patch = dict(section, op="replace_body", content="Calibration entry revised.", commit_message="Revise")
        raced("patch_section", patch, "patched", theirs, patched)

        theirs = patched.replace("note two", "note three")
        inserted = theirs.replace("## Notes", "## Added\n\nCalibration addition.\n\n## Notes")
        insert = dict(section, position="after", content="## Added\n\nCalibration addition.", commit_message="Add")
        raced("insert_section", insert, "inserted", theirs, inserted)

        rejected("patch_section", patch, "no changes made")
        rejected("patch_section", dict(patch, heading_path=top, op="replace", content=top), "drop_children=true")
        appended = inserted.replace("entry revised.\n", "entry revised.\n\nCalibration remark.\n")
        out = written("patch_section", dict(patch, op="append", content="Calibration remark."), "patched")
        assert out["revision"] == blob_id(appended) == stored(path)
        written("delete_document", {"repo": repo, "path": name, "expected_revision": blob_id(appended),
                                    "commit_message": "Remove"}, "deleted")

    # Without the listed host key the SSH server is not trusted: another key, no
    # key at all and no file.
    known_hosts = STATE / "app-known_hosts"
    listed = known_hosts.read_text()
    other_key = " ".join((STATE / "client-key.pub").read_text().split()[:2])
    unverified = {"repo": "ssh-handbook", "path": "unverified.md", "content": "# Unverified\n",
                  "commit_message": "Unverified"}
    for content in (f"[127.0.0.1]:2222 {other_key}\n", ""):
        known_hosts.write_text(content)
        rejected("create_document", unverified, "cannot read the branch", "nothing was committed")
    aside = known_hosts.rename(STATE / "known_hosts.aside")
    rejected("create_document", unverified, "cannot read the branch", "nothing was committed")
    aside.rename(known_hosts)
    # The same write passes once the key is listed again.
    known_hosts.write_text(listed)
    out = written("create_document", unverified, "created")
    written("delete_document", {"repo": "ssh-handbook", "path": "unverified.md", "expected_revision": out["revision"],
                                "commit_message": "Remove"}, "deleted")

    # Replace both credentials with ones that may only read.
    gitea(f"/repos/fixture-admin/handbook/keys/{key_id}", "DELETE")
    deploy_key(read_only=True)
    tokens.append(token("acceptance-read", "read:repository"))
    anchor = stored("docs/anchor.md")
    for repo in REPOS:
        for name, arguments in (
                ("create_document", {"path": "denied.md", "content": "# Denied\n"}),
                ("update_document", {"path": "anchor.md", "content": "# Denied\n", "expected_revision": anchor}),
                ("delete_document", {"path": "anchor.md", "expected_revision": anchor}),
                ("patch_section", {"filename": "anchor.md", "heading_path": "# Anchor", "op": "replace_body",
                                   "content": "Denied."}),
                ("insert_section", {"filename": "anchor.md", "heading_path": "# Anchor", "position": "after",
                                    "content": "## Denied"})):
            call = dict(arguments, repo=repo, commit_message="Denied")
            text = pushed_once(name, call, lambda: rejected(name, call, "write access"))
            for leak in ("127.0.0.1", "://", "remote:", "fatal:", *tokens):
                assert leak not in text, (leak, text)
        assert anchor in live_document(tool, repo, "anchor.md")
    secrets_in_fixture = tokens + [(STATE / n).read_text() for n in ("mcp-key", "pg-password", "admin-password")]
    secrets_in_fixture += [line for line in (STATE / "client-key").read_text().splitlines() if len(line) > 20 and "-" not in line]
    (STATE / "secrets").write_text("".join(value + "\n" for value in secrets_in_fixture))
    result = dict(gitea_version=version, transports=["https", "ssh"], image=os.environ["KB_ACCEPTANCE_IMAGE"],
                  created_blob=original, updated_blob=current, deleted_from_live_reads=True,
                  independent_corpus_roots=True, stale_references_refused=True,
                  writes_committed=True, conflicts_refused=True, read_only_credentials_rejected=True,
                  push_attempts_per_denied_write=1,
                  section_edits_kept_foreign_changes=True,
                  unverified_ssh_host_refused=True,
                  clones_restored_seconds=seconds)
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
