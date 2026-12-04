#!/usr/bin/env python3
"""A24 product simulation over the public ACD V2 REST and MCP surfaces.

The script plays a Coordinator, two Workers, a read-only member and a second
project. Grants use the documented `acd grant` deployment command; every content
operation uses /v2 or /mcp only. It runs in two phases so the caller can run GC
and restart the service between them:

  acd_product_sim.py setup  --state S --report R
  acd_product_sim.py verify --state S --report R [--inspect I]

Only the Python standard library is required. Passwords and share tokens are
never written to the report.
"""

import argparse
import base64
import hashlib
import json
import os
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = os.environ.get("ACD_URL", "http://127.0.0.1:28090").rstrip("/")
TOKENS = {
    "coordinator": os.environ.get("ACD_COORDINATOR_TOKEN", ""),
    "worker-a": os.environ.get("ACD_WORKER_A_TOKEN", ""),
    "worker-b": os.environ.get("ACD_WORKER_B_TOKEN", ""),
    "reader": os.environ.get("ACD_READER_TOKEN", ""),
}
ACD_BIN = os.environ.get("ACD_BIN", "")


class Failure(Exception):
    pass


def check(condition, message):
    if not condition:
        raise Failure(message)


def token(actor):
    value = TOKENS[actor]
    check(bool(value), "missing token for " + actor)
    return value


def call(method, path, actor=None, body=None, raw=False):
    data = None
    headers = {}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    if actor:
        headers["Authorization"] = "Bearer " + token(actor)
    request = urllib.request.Request(BASE + path, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            payload = response.read()
            status = response.status
            content_type = response.headers.get("Content-Type", "")
    except urllib.error.HTTPError as err:
        payload = err.read()
        status = err.code
        content_type = err.headers.get("Content-Type", "")
    if raw:
        return status, payload, content_type
    if payload and "application/json" in content_type:
        return status, json.loads(payload)
    return status, payload


def expect(status, want, label, body=None):
    if status != want:
        detail = body if isinstance(body, (str, bytes)) else json.dumps(body, ensure_ascii=False)
        raise Failure("%s: expected %d, got %d: %s" % (label, want, status, str(detail)[:400]))


def mcp(actor, method, params):
    payload = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode("utf-8")
    request = urllib.request.Request(BASE + "/mcp", data=payload, method="POST", headers={
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        "Authorization": "Bearer " + token(actor),
    })
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            envelope = json.loads(response.read())
    except urllib.error.HTTPError as err:
        raise Failure("MCP %s: HTTP %d %s" % (method, err.code, err.read()[:200]))
    if "error" in envelope:
        raise Failure("MCP %s: %s" % (method, envelope["error"]))
    return envelope.get("result") or {}


def mcp_tool(actor, name, arguments):
    result = mcp(actor, "tools/call", {"name": name, "arguments": arguments})
    text = ""
    content = result.get("content") or []
    if content:
        text = content[0].get("text", "")
    if result.get("isError"):
        raise Failure("MCP %s failed: %s" % (name, text))
    return result.get("structuredContent") or {}


def grant(space, actor, role):
    check(bool(ACD_BIN), "ACD_BIN is required for grants")
    proc = subprocess.run([ACD_BIN, "grant", "--space", space, "--actor", actor, "--role", role],
                          capture_output=True, text=True)
    if proc.returncode != 0:
        raise Failure("grant %s %s %s: %s" % (space, actor, role, proc.stderr.strip()))


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def create_space(actor, name, mode="free", folders=None):
    body = {"request_id": "sim-space-" + name, "name": name, "mode": mode}
    if folders:
        body["folders"] = folders
    status, out = call("POST", "/v2/spaces", actor, body)
    expect(status, 201, "create space " + name, out)
    return out


def entries(actor, space, parent=""):
    query = "?parent_id=" + parent if parent else ""
    status, out = call("GET", "/v2/spaces/%s/entries%s" % (space, query), actor)
    expect(status, 200, "entry list", out)
    return out["entries"]


def tree(actor, space, parent="", depth=0):
    rows = []
    for entry in entries(actor, space, parent):
        rows.append({"kind": entry["kind"], "path": entry["path"], "id": entry["id"],
                     "head": (entry.get("file") or {}).get("version_id")})
        if entry["kind"] == "folder" and depth < 2:
            rows.extend(tree(actor, space, entry["id"], depth + 1))
    return rows


def get_file(actor, space, file_id):
    status, out = call("GET", "/v2/spaces/%s/files/%s" % (space, file_id), actor)
    expect(status, 200, "get file", out)
    return out


def version_list(actor, space, file_id):
    status, out = call("GET", "/v2/spaces/%s/files/%s/versions?limit=200" % (space, file_id), actor)
    expect(status, 200, "version list", out)
    return out["versions"]


def search(actor, space, query):
    status, out = call("GET", "/v2/spaces/%s/search?q=%s&limit=50" % (space, urllib.parse.quote(query)), actor)
    expect(status, 200, "search", out)
    return out["hits"]


def read_content(actor, space, version_id):
    status, payload, _ = call("GET", "/v2/spaces/%s/versions/%s/content" % (space, version_id), actor, raw=True)
    expect(status, 200, "read content", payload)
    return payload


class Recorder:
    def __init__(self, phase):
        self.report = {"phase": phase, "base": BASE, "steps": [], "note": "share tokens and actor tokens are redacted"}

    def add(self, step, method, path, status, **extra):
        row = {"step": step, "method": method, "path": path, "status": status}
        row.update(extra)
        self.report["steps"].append(row)
        return row


def load_state(path):
    with open(path) as handle:
        return json.load(handle)


def save_state(path, state):
    tmp = path + ".tmp"
    with open(tmp, "w") as handle:
        json.dump(state, handle, indent=2, sort_keys=True)
        handle.flush()
        os.fsync(handle.fileno())
    os.replace(tmp, path)
    os.chmod(path, 0o600)


def setup(state, state_path, report_path):
    rec = Recorder("setup")
    # The caller supplies actor IDs via the state file's "actors" mapping so the
    # grants and the tokens refer to the same identities.
    actors = state["actors"]
    coordinator = "coordinator"

    # 1. Two free working spaces and two long-term spaces with the same template.
    folder_template = ["/Research", "/Decisions", "/Deliverables"]
    free_a = create_space(coordinator, "Worker A workspace")
    free_b = create_space(coordinator, "Worker B workspace")
    long_1 = create_space(coordinator, "Long-term project", "fixed", folder_template)
    long_2 = create_space(coordinator, "Another project", "fixed", folder_template)
    rec.add("create spaces", "REST", "/v2/spaces", 201,
            spaces={"free_a": free_a["id"], "free_b": free_b["id"], "long_1": long_1["id"], "long_2": long_2["id"]})

    grant(free_a["id"], actors["worker-a"], "writer")
    grant(free_b["id"], actors["worker-b"], "writer")
    grant(long_1["id"], actors["reader"], "reader")
    rec.add("minimal grants", "CLI", "acd grant", 0,
            grants={"worker-a": "writer on free_a", "worker-b": "writer on free_b",
                    "reader": "reader on long_1"})

    # 2. Same-named drafts through MCP and REST, with source metadata.
    mcp_tool("worker-a", "folder_create", {"space_id": free_a["id"], "path": "/research"})
    status, out = call("POST", "/v2/spaces/%s/folders" % free_b["id"], "worker-b", {"path": "/research"})
    expect(status, 201, "worker B folder", out)
    draft_a_text = "A-side research draft: field notes, 中文调研草稿\n"
    draft_b_text = "B-side competing draft: unrelated hypothesis\n"
    a = mcp_tool("worker-a", "file_write", {
        "space_id": free_a["id"], "request_id": "sim-draft-a", "path": "/research/draft.md",
        "text": draft_a_text, "metadata": {"source": "worker-a", "channel": "mcp"},
    })
    rec.add("worker A draft", "MCP", "file_write", 0, file_id=a["file_id"], version_id=a["version_id"], hash=a["hash"])
    status, b = call("POST", "/v2/spaces/%s/writes" % free_b["id"], "worker-b", {
        "request_id": "sim-draft-b", "path": "/research/draft.md",
        "data_base64": base64.b64encode(draft_b_text.encode()).decode(),
        "metadata": {"source": "worker-b", "channel": "rest"},
    })
    expect(status, 201, "worker B draft", b)
    rec.add("worker B draft", "REST", "/writes", status, file_id=b["file_id"], version_id=b["version_id"], hash=b["hash"])
    board = {"refs": [
        {"space_id": free_a["id"], "version_id": a["version_id"], "file_id": a["file_id"], "hash": a["hash"], "label": "worker-a draft"},
        {"space_id": free_b["id"], "version_id": b["version_id"], "file_id": b["file_id"], "hash": b["hash"], "label": "worker-b draft"},
    ]}

    # 3. Long-term spaces stay empty; the coordinator copies A's exact version.
    before = tree(coordinator, long_1["id"])
    check(all(row["kind"] == "folder" for row in before), "long-term space already has files: %r" % before)
    check(len(before) == len(folder_template), "unexpected template tree: %r" % before)
    hits = search(coordinator, free_a["id"], "调研草稿")
    check(len(hits) == 1 and hits[0]["version_id"] == a["version_id"], "coordinator search did not find A's draft")
    rec.add("coordinator search", "REST", "/search", 200, hits=[h["version_id"] for h in hits])
    status, v1 = call("POST", "/v2/spaces/%s/writes" % long_1["id"], coordinator, {
        "request_id": "sim-deliver-v1", "path": "/Research/draft.md",
        "source_version": {"space_id": free_a["id"], "version_id": a["version_id"]},
    })
    expect(status, 201, "deliver V1", v1)
    check(v1["hash"] == a["hash"], "V1 hash differs from the selected draft")
    board["long_term"] = {"space_id": long_1["id"], "file_id": v1["file_id"], "v1": v1["version_id"], "hash": v1["hash"]}
    rec.add("deliver V1", "REST", "/writes", status, file_id=v1["file_id"], version_id=v1["version_id"], hash=v1["hash"])
    for bad_path in ("/Other/draft.md", "/root.md"):
        status, err = call("POST", "/v2/spaces/%s/writes" % long_1["id"], coordinator, {
            "request_id": "sim-bad-" + bad_path.replace("/", "-"), "path": bad_path, "data_base64": "eA==",
        })
        check(status in (403, 404), "template escape %s was accepted" % bad_path)
        rec.add("template rejection", "REST", "/writes " + bad_path, status, code=err.get("error") if isinstance(err, dict) else "")

    # 4. Two editors race on V1; one conflicts, rereads and commits V3.
    grant(long_1["id"], actors["worker-a"], "writer")
    grant(long_1["id"], actors["worker-b"], "writer")
    results = {}

    def update(actor, text, request_id):
        status, out = call("POST", "/v2/spaces/%s/writes" % long_1["id"], actor, {
            "request_id": request_id, "file_id": v1["file_id"], "base_version": v1["version_id"],
            "data_base64": base64.b64encode(text.encode()).decode(),
        })
        results[actor] = (status, out)

    start = threading.Barrier(2)
    threads = [
        threading.Thread(target=lambda: (start.wait(), update("worker-a", "merged deliverable A\n", "sim-merge-a"))),
        threading.Thread(target=lambda: (start.wait(), update("worker-b", "merged deliverable B\n", "sim-merge-b"))),
    ]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    winners = [actor for actor, (status, _) in results.items() if status == 200]
    conflicts = [actor for actor, (status, _) in results.items() if status == 409]
    check(len(winners) == 1 and len(conflicts) == 1, "expected one winner and one conflict: %r" % results)
    winner, loser = winners[0], conflicts[0]
    v2 = results[winner][1]
    rec.add("concurrent update", "REST", "/writes", 200, winner=winner, version_id=v2["version_id"])
    rec.add("concurrent update", "REST", "/writes", 409, loser=loser, code=results[loser][1].get("error"))
    head = get_file(loser, long_1["id"], v1["file_id"])
    status, v3 = call("POST", "/v2/spaces/%s/writes" % long_1["id"], loser, {
        "request_id": "sim-merge-" + loser, "file_id": v1["file_id"], "base_version": head["head"]["id"],
        "data_base64": base64.b64encode(b"merged deliverable V3: final text\n").decode(),
    })
    expect(status, 200, "merged V3", v3)
    rec.add("merged V3", "REST", "/writes", status, version_id=v3["version_id"], merged_by=loser)

    # Reader sees only the current version; V1 remains addressable by id.
    hits = search("reader", long_1["id"], "merged deliverable")
    check(len(hits) == 1 and hits[0]["version_id"] == v3["version_id"], "reader search did not return only V3: %r" % hits)
    check(read_content("reader", long_1["id"], v1["version_id"]) == draft_a_text.encode(), "reader V1 bytes differ")
    status, _ = call("GET", "/v2/spaces/%s" % long_2["id"], "reader")
    check(status == 404, "reader can see the other project")
    status, _ = call("GET", "/v2/spaces/%s" % long_2["id"], "worker-a")
    check(status == 404, "worker A can see the other project")
    rec.add("isolation", "REST", "/v2/spaces", 404, other_project=long_2["id"])

    # 5. A temporary share works, then expires; working drafts are deleted.
    status, share = call("POST", "/v2/spaces/%s/shares" % free_a["id"], coordinator, {
        "file_id": a["file_id"], "version_id": a["version_id"], "ttl_seconds": 1,
    })
    expect(status, 201, "share", share)
    status, payload, _ = call("GET", "/s/" + share["token"], raw=True)
    check(status == 200 and payload == draft_a_text.encode(), "share did not serve A's draft")
    rec.add("temporary share", "REST", "/s/<redacted>", status, share_id=share["id"])
    time.sleep(1.4)
    status, _, _ = call("GET", "/s/" + share["token"], raw=True)
    check(status == 404, "expired share still resolves")
    rec.add("expired share", "REST", "/s/<redacted>", status, share_id=share["id"])

    for actor, space, file_id in (("worker-a", free_a["id"], a["file_id"]), ("worker-b", free_b["id"], b["file_id"])):
        current = get_file(actor, space, file_id)
        status, out = call("DELETE", "/v2/spaces/%s/files/%s?revision=%d" % (space, file_id, current["revision"]), actor)
        expect(status, 204, "delete working draft", out)
        rec.add("delete working draft", "REST", "/files/" + file_id, status, space=space)
    status, _ = call("GET", "/v2/spaces/%s/files/%s" % (free_a["id"], a["file_id"]), "worker-a")
    check(status == 404, "deleted draft still resolves")
    status, _ = call("GET", "/v2/spaces/%s/files/%s" % (free_b["id"], b["file_id"]), "worker-b")
    check(status == 404, "deleted B draft still resolves")

    # 6. The unselected draft never entered the long-term space.
    check(search(coordinator, long_1["id"], "competing hypothesis") == [], "B's draft leaked into the long-term space")
    research = entries(coordinator, long_1["id"])
    check(len(research) == len(folder_template), "long-term root changed unexpectedly: %r" % research)
    research_folder = next(e for e in research if e["path"] == "/Research")
    research_files = entries(coordinator, long_1["id"], research_folder["id"])
    check(len(research_files) == 1 and research_files[0]["path"] == "/Research/draft.md",
          "unexpected Research content: %r" % research_files)

    state.update({
        "spaces": {"free_a": free_a["id"], "free_b": free_b["id"], "long_1": long_1["id"], "long_2": long_2["id"]},
        "drafts": {"a": a, "b": b},
        "long_term": {"space_id": long_1["id"], "file_id": v1["file_id"], "v1": v1["version_id"],
                      "v2": v2["version_id"], "v3": v3["version_id"], "hash": v1["hash"]},
        "board": board,
        "share": {"id": share["id"], "token": share["token"], "space_id": free_a["id"]},
        "tree_before": before,
        "tree_after": tree(coordinator, long_1["id"]),
        "versions": version_list(coordinator, long_1["id"], v1["file_id"]),
    })
    save_state(state_path, state)
    rec.report.update({
        "spaces": state["spaces"], "board": board, "tree_before": before,
        "tree_after": state["tree_after"], "logical_versions": len(state["versions"]),
        "versions": [{"id": v["id"], "seq": v["seq"], "hash": v["hash"], "author": v["author"]} for v in state["versions"]],
        "share": {"id": share["id"], "token": "<redacted>"},
        "concurrent": {"winner": winner, "loser": loser},
    })
    write_report(report_path, rec.report)
    print("A24 SETUP PASS: long-term V1 %s, V3 %s, logical versions %d" %
          (v1["version_id"], v3["version_id"], len(state["versions"])))


def verify(state_path, report_path, inspect_path):
    state = load_state(state_path)
    rec = Recorder("verify")
    coordinator = "coordinator"
    long_term = state["long_term"]
    check(get_file(coordinator, long_term["space_id"], long_term["file_id"])["head"]["id"] == long_term["v3"],
          "V3 is not the current head after restart")
    data = read_content(coordinator, long_term["space_id"], long_term["v1"])
    check(sha256(data) == long_term["hash"], "V1 bytes do not match the Board SHA-256")
    rec.add("long-term V1 after GC/restart", "REST", "/versions/" + long_term["v1"] + "/content", 200,
            sha256=long_term["hash"], size=len(data))

    hits = search(coordinator, long_term["space_id"], "merged deliverable")
    check(len(hits) == 1 and hits[0]["version_id"] == long_term["v3"], "default search is not V3-only: %r" % hits)
    rec.add("default search", "REST", "/search", 200, hit_version=hits[0]["version_id"])
    check(search(coordinator, long_term["space_id"], "A-side research draft") == [], "V1 text still in the default index")
    check(search(coordinator, long_term["space_id"], "competing hypothesis") == [], "unselected draft is in the long-term space")

    status, _, _ = call("GET", "/s/" + state["share"]["token"], raw=True)
    check(status == 404, "expired share resolves after restart")
    rec.add("expired share after restart", "REST", "/s/<redacted>", status)

    for key in ("free_a", "free_b"):
        status, _ = call("GET", "/v2/spaces/%s/files/%s" % (state["spaces"][key], state["drafts"][key[5:]]["file_id"]), coordinator)
        check(status == 404, "working draft %s still resolves" % key)
    rec.add("working drafts invalid", "REST", "/files", 404, spaces=[state["spaces"]["free_a"], state["spaces"]["free_b"]])

    status, _ = call("POST", "/v2/spaces/%s/writes" % long_term["space_id"], "reader", {
        "request_id": "sim-reader-write", "path": "/Research/reader.md", "data_base64": "eA==",
    })
    check(status == 403, "reader can write after restart")
    rec.add("reader write rejected", "REST", "/writes", status)

    versions = version_list(coordinator, long_term["space_id"], long_term["file_id"])
    check(len(versions) == 3, "expected three logical versions, got %d" % len(versions))
    report = {
        "phase": "verify", "steps": rec.report["steps"],
        "long_term": long_term, "logical_versions": len(versions),
        "versions": [{"id": v["id"], "seq": v["seq"], "hash": v["hash"], "author": v["author"]} for v in versions],
        "default_search_hits": [h["version_id"] for h in hits],
        "note": "share tokens and actor tokens are redacted",
    }
    if inspect_path:
        with open(inspect_path) as handle:
            inspect = json.load(handle)
        report["physical"] = {
            "blob_rows": inspect.get("blobs"),
            "orphan_blobs": inspect.get("orphan_blobs"),
            "total_blob_bytes": inspect.get("total_blob_bytes"),
            "live_files": inspect.get("live_files"),
            "versions": inspect.get("versions"),
        }
    write_report(report_path, report)
    print("A24 VERIFY PASS: V1 sha256 %s, V3 head, %d versions" % (long_term["hash"], len(versions)))


def write_report(path, report):
    with open(path, "w") as handle:
        json.dump(report, handle, indent=2, sort_keys=True, ensure_ascii=False)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("phase", choices=["setup", "verify"])
    parser.add_argument("--state", required=True)
    parser.add_argument("--report", required=True)
    parser.add_argument("--inspect")
    args = parser.parse_args()
    state = load_state(args.state) if os.path.exists(args.state) else {}
    if args.phase == "setup":
        actors = {
            "coordinator": os.environ.get("ACD_COORDINATOR_ID", "coordinator"),
            "worker-a": os.environ.get("ACD_WORKER_A_ID", "worker-a"),
            "worker-b": os.environ.get("ACD_WORKER_B_ID", "worker-b"),
            "reader": os.environ.get("ACD_READER_ID", "reader"),
        }
        state.update({"actors": actors})
        setup(state, args.state, args.report)
    else:
        verify(args.state, args.report, args.inspect)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Failure as err:
        print("A24 FAIL: %s" % err, file=sys.stderr)
        sys.exit(1)
