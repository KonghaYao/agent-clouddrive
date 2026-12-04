#!/usr/bin/env python3
"""End-to-end smoke test for the generic ACD V2 REST and MCP surfaces.

Requires only the Python standard library. The caller supplies a running
service, an actor token with create_space and a second actor token without it.
The script creates disposable spaces and prints PASS lines on success.
"""

import base64
import hashlib
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
import uuid

RUN_ID = os.environ.get("ACD_SMOKE_RUN_ID", "").strip() or "run-" + uuid.uuid4().hex[:12]


def request_id(name):
    """Scope idempotency keys to one smoke run.

    A stable run id lets a restart replay the same requests, while a fresh id
    stops a later run from replaying state whose blobs no longer exist.
    """
    return name + ":" + RUN_ID


def env(name):
    value = os.environ.get(name)
    if not value:
        fail("missing environment variable " + name)
    return value


def fail(message):
    print("FAIL " + message, file=sys.stderr)
    sys.exit(1)


def call(method, url, token=None, body=None, raw=False):
    data = None
    headers = {"Accept": "application/json"}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    request = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            payload = response.read()
            if raw:
                return response.status, payload, dict(response.headers)
            return response.status, json.loads(payload) if payload else None, dict(response.headers)
    except urllib.error.HTTPError as err:
        payload = err.read()
        try:
            decoded = json.loads(payload)
        except ValueError:
            decoded = {"raw": payload.decode("utf-8", "replace")}
        return err.code, decoded, dict(err.headers)


def expect(status, want, label, body):
    if status != want:
        fail("%s: expected HTTP %d, got %d: %s" % (label, want, status, preview(body)))


def preview(body):
    if isinstance(body, bytes):
        return body[:80]
    return str(body)[:200]


def main():
    base = env("ACD_URL").rstrip("/")
    admin = env("ACD_ADMIN_TOKEN")
    outsider = env("ACD_OUTSIDER_TOKEN")
    admin_id = env("ACD_ADMIN_ID")
    outsider_id = env("ACD_OUTSIDER_ID")

    # --- REST: space creation -------------------------------------------------
    status, space, _ = call("POST", base + "/v2/spaces", admin, {
        "request_id": request_id("smoke-space-a"),
        "name": "smoke-a",
        "mode": "free",
    })
    expect(status, 201, "create space", space)
    space_id = space["id"]
    print("PASS created space %s" % space_id)

    status, other, _ = call("POST", base + "/v2/spaces", admin, {
        "request_id": request_id("smoke-space-b"),
        "name": "smoke-b",
        "mode": "free",
    })
    expect(status, 201, "create second space", other)
    other_id = other["id"]
    print("PASS created second space %s" % other_id)

    # --- REST: create, update, read, history ---------------------------------
    v1_body = "hello v1 中文\n".encode("utf-8")
    status, first, _ = call("POST", base + "/v2/spaces/%s/writes" % space_id, admin, {
        "request_id": request_id("smoke-write-v1"),
        "path": "/hello.md",
        "data_base64": base64.b64encode(v1_body).decode("ascii"),
        "metadata": {"kind": "note"},
    })
    expect(status, 201, "write v1", first)
    v1_hash = hashlib.sha256(v1_body).hexdigest()
    if first["hash"] != v1_hash:
        fail("write v1 returned hash %s, want %s" % (first["hash"], v1_hash))
    print("PASS wrote v1 %s" % first["version_id"])

    v2_body = "hello v2 final\n".encode("utf-8")
    status, second, _ = call("POST", base + "/v2/spaces/%s/writes" % space_id, admin, {
        "request_id": request_id("smoke-write-v2"),
        "file_id": first["file_id"],
        "base_version": first["version_id"],
        "data_base64": base64.b64encode(v2_body).decode("ascii"),
    })
    expect(status, 200, "write v2", second)
    if second["seq"] != 2:
        fail("v2 seq is %s, want 2" % second["seq"])
    print("PASS wrote v2 %s" % second["version_id"])

    # Idempotency: the same request id must replay the same result.
    status, replay, _ = call("POST", base + "/v2/spaces/%s/writes" % space_id, admin, {
        "request_id": request_id("smoke-write-v1"),
        "path": "/hello.md",
        "data_base64": base64.b64encode(v1_body).decode("ascii"),
        "metadata": {"kind": "note"},
    })
    expect(status, 201, "replay v1", replay)
    if replay["version_id"] != first["version_id"]:
        fail("replay returned a different version")
    print("PASS replayed v1 idempotently")

    status, resolved, _ = call("GET", base + "/v2/spaces/%s/resolve?path=%s" % (
        space_id, urllib.parse.quote("/hello.md")), admin)
    expect(status, 200, "resolve file", resolved)
    if resolved["file"]["seq"] != 2:
        fail("resolve did not return the current head")
    print("PASS resolved head seq 2")

    status, versions, _ = call("GET", base + "/v2/spaces/%s/files/%s/versions" % (
        space_id, first["file_id"]), admin)
    expect(status, 200, "list versions", versions)
    if len(versions["versions"]) != 2:
        fail("expected 2 versions, got %d" % len(versions["versions"]))
    print("PASS listed 2 versions")

    status, body, _ = call("GET", base + "/v2/spaces/%s/versions/%s/content" % (
        space_id, first["version_id"]), admin, raw=True)
    expect(status, 200, "read v1 content", preview(body))
    if hashlib.sha256(body).hexdigest() != v1_hash:
        fail("v1 content hash mismatch after update")
    print("PASS read pinned v1 content by hash")

    # --- REST: search only sees the latest version ---------------------------
    status, found, _ = call("GET", base + "/v2/spaces/%s/search?q=%s" % (
        space_id, urllib.parse.quote("final")), admin)
    expect(status, 200, "search v2", found)
    if len(found["hits"]) != 1 or found["hits"][0]["seq"] != 2:
        fail("search did not return only the latest version: %s" % found)
    status, stale, _ = call("GET", base + "/v2/spaces/%s/search?q=%s" % (
        space_id, urllib.parse.quote("中文")), admin)
    expect(status, 200, "search old text", stale)
    if stale["hits"]:
        fail("search returned text from a superseded version")
    print("PASS search indexes only the current version")

    # --- REST: cross-space copy and authorization ----------------------------
    status, copied, _ = call("POST", base + "/v2/spaces/%s/writes" % other_id, admin, {
        "request_id": request_id("smoke-copy"),
        "path": "/copied.md",
        "source_version": {"space_id": space_id, "version_id": first["version_id"]},
    })
    expect(status, 201, "cross-space copy", copied)
    if copied["hash"] != v1_hash:
        fail("copied hash differs from source")
    status, copy_body, _ = call("GET", base + "/v2/spaces/%s/versions/%s/content" % (
        other_id, copied["version_id"]), admin, raw=True)
    expect(status, 200, "read copy", preview(copy_body))
    if copy_body != v1_body:
        fail("copied bytes differ from source")
    print("PASS copied a fixed version across spaces")

    status, hidden, _ = call("GET", base + "/v2/spaces/%s" % space_id, outsider)
    expect(status, 404, "outsider space access", hidden)
    print("PASS outsider cannot see the space")

    # --- REST: owner-managed grants ------------------------------------------
    grants_url = base + "/v2/spaces/%s/grants" % space_id
    outsider_url = grants_url + "/" + urllib.parse.quote(outsider_id, safe="")
    status, _, _ = call("GET", grants_url, outsider)
    expect(status, 404, "outsider list grants", None)
    status, grant, _ = call("PUT", outsider_url, admin, {"role": "reader"})
    expect(status, 200, "grant outsider reader", grant)
    if grant.get("actor_id") != outsider_id or grant.get("role") != "reader" or not grant.get("created_at"):
        fail("unexpected reader grant: %s" % grant)
    status, visible, _ = call("GET", base + "/v2/spaces/%s" % space_id, outsider)
    expect(status, 200, "reader sees the space", visible)
    status, forbidden, _ = call("GET", grants_url, outsider)
    expect(status, 403, "reader lists grants", forbidden)
    status, forbidden, _ = call("POST", base + "/v2/spaces/%s/writes" % space_id, outsider, {
        "request_id": request_id("smoke-grant-reader-write"),
        "path": "/reader-write.md",
        "data_base64": base64.b64encode(b"no").decode("ascii"),
    })
    expect(status, 403, "reader write", forbidden)
    status, grant, _ = call("PUT", outsider_url, admin, {"role": "writer"})
    expect(status, 200, "grant outsider writer", grant)
    status, written, _ = call("POST", base + "/v2/spaces/%s/writes" % space_id, outsider, {
        "request_id": request_id("smoke-grant-write"),
        "path": "/writer.md",
        "data_base64": base64.b64encode(b"writer").decode("ascii"),
    })
    expect(status, 201, "writer write", written)
    status, forbidden, _ = call("PUT", grants_url + "/" + urllib.parse.quote(admin_id, safe=""), outsider, {
        "role": "reader",
    })
    expect(status, 403, "writer manages grants", forbidden)
    status, _, _ = call("DELETE", outsider_url, admin)
    expect(status, 204, "revoke outsider", None)
    status, gone, _ = call("GET", base + "/v2/spaces/%s" % space_id, outsider)
    expect(status, 404, "revoked outsider", gone)
    status, conflict, _ = call("PUT", grants_url + "/" + urllib.parse.quote(admin_id, safe=""), admin, {
        "role": "reader",
    })
    expect(status, 409, "demote last owner", conflict)
    status, conflict, _ = call("DELETE", grants_url + "/" + urllib.parse.quote(admin_id, safe=""), admin)
    expect(status, 409, "revoke last owner", conflict)
    print("PASS owner-managed grants are immediate and preserve the last owner")

    # --- REST: share lifecycle ----------------------------------------------
    status, share, _ = call("POST", base + "/v2/spaces/%s/shares" % space_id, admin, {
        "file_id": first["file_id"],
        "version_id": first["version_id"],
        "ttl_seconds": 3600,
    })
    expect(status, 201, "create share", share)
    token = share["token"]
    if not token:
        fail("share response omitted the one-time token")
    status, shared, headers = call("GET", base + "/s/" + urllib.parse.quote(token), raw=True)
    expect(status, 200, "read share", preview(shared))
    if hashlib.sha256(shared).hexdigest() != v1_hash:
        fail("shared bytes differ from pinned version")
    print("PASS share serves the pinned version without a bearer token")

    status, _, _ = call("DELETE", base + "/v2/spaces/%s/shares/%s" % (space_id, share["id"]), admin)
    expect(status, 204, "revoke share", None)
    status, revoked, _ = call("GET", base + "/s/" + urllib.parse.quote(token))
    expect(status, 404, "read revoked share", revoked)
    print("PASS revoked share stops resolving")

    # --- MCP: initialize, list tools, query the same store -------------------
    mcp_headers = {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
    }

    def mcp(method, params, expect_result=True):
        request = urllib.request.Request(
            base + "/mcp",
            data=json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(),
            headers=dict(mcp_headers, Authorization="Bearer " + admin),
            method="POST",
        )
        try:
            with urllib.request.urlopen(request, timeout=30) as response:
                payload = json.loads(response.read())
        except urllib.error.HTTPError as err:
            fail("MCP %s failed with HTTP %d: %s" % (method, err.code, err.read()[:400]))
        if "error" in payload:
            fail("MCP %s returned an error: %s" % (method, payload["error"]))
        if expect_result and "result" not in payload:
            fail("MCP %s returned no result" % method)
        return payload.get("result")

    init = mcp("initialize", {
        "protocolVersion": "2025-06-18",
        "capabilities": {},
        "clientInfo": {"name": "acd-smoke", "version": "1.0"},
    })
    if not init.get("serverInfo", {}).get("name"):
        fail("MCP initialize returned no serverInfo")
    print("PASS MCP initialize")

    tools = mcp("tools/list", {})
    names = {tool["name"] for tool in tools.get("tools", [])}
    required = {"space_list", "space_get", "entry_list", "entry_resolve", "folder_create",
                "folder_move", "folder_delete", "file_write", "file_get", "file_update",
                "file_delete", "version_list", "version_read", "file_search",
                "grant_list", "grant_set", "grant_revoke"}
    missing = required - names
    if missing:
        fail("MCP tools missing: %s" % sorted(missing))
    if len(names) != 17:
        fail("MCP listed %d tools, want 17: %s" % (len(names), sorted(names)))
    print("PASS MCP listed %d tools" % len(names))

    listed = mcp("tools/call", {"name": "space_list", "arguments": {}})
    spaces = (listed.get("structuredContent") or {}).get("spaces") or []
    if not any(item["id"] == space_id for item in spaces):
        fail("MCP space_list did not include the REST-created space")
    print("PASS MCP space_list sees REST data")

    searched = mcp("tools/call", {"name": "file_search", "arguments": {
        "space_id": space_id, "query": "final",
    }})
    hits = (searched.get("structuredContent") or {}).get("hits") or []
    if len(hits) != 1 or hits[0]["version_id"] != second["version_id"]:
        fail("MCP file_search did not return the latest version")
    print("PASS MCP file_search returns the latest version")

    print("SMOKE PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main())
