#!/usr/bin/env python3
"""Exercise the running Library API using two isolated disposable spaces.

Set ACD_URL to the service origin and ACD_TOKEN / ACD_OTHER_TOKEN to writer
tokens for distinct test spaces. This creates a template and permanent versions.
Use fresh spaces for the first run. Subsequent runs use unique file names.
"""
import base64
import hashlib
import json
import os
import uuid
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import HTTPRedirectHandler, Request, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def check(ok, message):
    if not ok:
        raise AssertionError(message)


def encode(data):
    return base64.b64encode(data).decode("ascii")


def main():
    origin = os.environ["ACD_URL"].rstrip("/")
    writer = os.environ["ACD_TOKEN"]
    other = os.environ["ACD_OTHER_TOKEN"]
    check(writer and other and writer != other, "Need two distinct writer tokens")
    opener = build_opener(NoRedirect)

    def call(method, path, body=None, *, token=writer, status=(200,), binary=False):
        headers = {"Authorization": "Bearer " + token} if token else {}
        if path == "/mcp":
            headers["Accept"] = "application/json, text/event-stream"
            headers["MCP-Protocol-Version"] = "2025-06-18"
        data = None
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode()
        req = Request(origin + path, data=data, method=method, headers=headers)
        try:
            response = opener.open(req, timeout=15)
        except HTTPError as error:
            response = error
        with response:
            label = "/s/..." if path.startswith("/s/") else path.split("?")[0]
            check(response.status in status,
                  f"{method} {label} expected {status}, got {response.status}")
            content = response.read()
            if response.status >= 400 or not content:
                return None
            return content if binary else json.loads(content)

    def rpc(method, params, token=writer):
        req = {"jsonrpc": "2.0", "id": uuid.uuid4().hex, "method": method, "params": params}
        reply = call("POST", "/mcp", req, token=token)
        check(reply.get("id") == req["id"] and "result" in reply, "MCP " + method)
        return reply["result"]

    def tool(name, args, token=writer, missing=False):
        result = rpc("tools/call", {"name": name, "arguments": args}, token)
        if missing:
            check(result.get("isError") and result["content"][0]["text"] == "not found",
                  "MCP cross-space denial")
            return None
        check(not result.get("isError"), "MCP " + name)
        return result["structuredContent"]

    run = uuid.uuid4().hex
    name = f"调研-{run}.md"
    path = "/Research/" + name
    term = "协作资料库" + run
    original = ("# 研究记录\n" + term).encode()
    revised = ("# 修订版本\n" + run).encode()
    lib = "/v2/library"
    files = lib + "/files"
    artifacts = "/v2/artifacts"

    def search(query, token=writer):
        hits = call("GET", lib + "/search?" + urlencode({"q": query}), token=token)
        return [v["id"] for v in hits]

    call("GET", "/healthz", token=None)
    call("GET", lib, token=None, status=(401,))
    for token in (writer, other):
        call("PUT", lib, {"folders": ["/Research"]}, token=token, status=(204,))
    artifact = call("POST", artifacts, {
        "name": name, "data": encode(original), "session": run,
        "task": "research", "ttl_seconds": 600,
    })
    aid = artifact["id"]
    source = artifacts + "/" + aid
    check(artifact["hash"] == hashlib.sha256(original).hexdigest(), "artifact hash")
    check(call("GET", source, binary=True) == original, "original bytes")
    items = call("GET", artifacts + "?session=" + run + "&task=research")
    check([item["id"] for item in items] == [aid], "session/task lookup")
    check(not search(term), "unarchived artifact appeared in Library")
    print("PASS  original upload and task lookup, explicit inclusion in Library")

    share = call("POST", source + "/shares", {"ttl_seconds": 120})["token"]
    public = "/s/" + share
    try:
        check(call("GET", public, token=None, binary=True) == original, "shared bytes")
    finally:
        call("DELETE", "/v2/shares/" + share, status=(204,))
    call("GET", public, token=None, status=(404,))
    print("PASS  explicit share and revocation")

    archive = {"path": path, "artifact_id": aid, "request_id": run}
    call("POST", files, dict(archive, path="/Unsorted/" + name), status=(400, 403))
    first = call("POST", files, archive)
    v1 = first["id"]
    check(first["hash"] == artifact["hash"] and first["artifact_id"] == aid, "source")
    check(call("POST", files, archive)["id"] == v1, "archive retry")
    check(search(term) == [v1] and search(name) == [v1], "Chinese body and filename")
    print("PASS  template, archive, retry, Chinese content and filename search")

    update = {"path": path, "base_version": v1, "request_id": run + "-2",
              "data": encode(revised)}
    second = call("POST", files, update)
    v2 = second["id"]
    check(second["file_id"] == first["file_id"] and v2 != v1, "version identity")
    call("POST", files, dict(update, request_id=run + "-3"), status=(409,))
    history = files + "/" + first["file_id"] + "/versions"
    versions = call("GET", history)
    check(len(versions) == 2 and {v["id"] for v in versions} == {v1, v2}, "history")
    old = lib + "/versions/" + v1
    check(call("GET", old, binary=True) == original, "old version")
    check(call("GET", lib + "/versions/" + v2, binary=True) == revised, "new version")
    heads = [v["id"] for v in call("GET", lib)["files"] if v["path"] == path]
    check(heads == [v2] and search(name) == [v2] and not search(term), "latest only")
    print("PASS  update, stale-write rejection, history, current tree and index")

    for resource in (source, old, history):
        call("GET", resource, token=other, status=(404,))
    call("POST", files, archive, token=other, status=(404,))
    check(not search(name, other), "cross-space search")
    print("PASS  separate spaces for artifacts, archives, versions and search")

    for token in (writer, other):
        hello = rpc("initialize", {
            "protocolVersion": "2025-06-18", "capabilities": {},
            "clientInfo": {"name": "library-smoke", "version": "1"},
        }, token)
        check(hello["protocolVersion"] == "2025-06-18", "MCP protocol")
        call("POST", "/mcp", {"jsonrpc": "2.0", "method": "notifications/initialized"},
             token=token, status=(202,))
    created = tool("artifact_create", {"name": name, "text": original.decode(),
                                       "session": run, "ttl_seconds": 600})
    archived = call("POST", files, {"path": "/Research/mcp-" + name,
                                    "artifact_id": created["id"], "request_id": run + "-mcp"})
    args = {"version_id": archived["id"]}
    read = tool("library_read", args)
    check(read["text"].encode() == original and read["version"]["id"] == archived["id"],
          "MCP read after REST archive")
    tool("library_read", args, other, missing=True)
    print("PASS  MCP create, REST archive, MCP pinned read and cross-space denial")


if __name__ == "__main__":
    main()
