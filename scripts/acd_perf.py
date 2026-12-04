#!/usr/bin/env python3
"""Single-node ACD V2 baseline: fixed-seed writes, history updates and search.

Every operation uses the public REST surface, so the numbers include HTTP,
authentication, PostgreSQL and blob storage. The script reports latencies and
error counts only; it does not assert a performance threshold.
"""
import argparse
import base64
import json
import os
import platform
import random
import statistics
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

TIMEOUT = 60


def call(method, url, token, body=None):
    data = None
    headers = {"Authorization": "Bearer " + token}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    start = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
            payload = resp.read()
            code = resp.status
    except urllib.error.HTTPError as err:
        payload = err.read()
        code = err.code
    elapsed = time.perf_counter() - start
    try:
        decoded = json.loads(payload) if payload else None
    except ValueError:
        decoded = None
    return code, decoded, elapsed


def percentile(values, fraction):
    if not values:
        return 0.0
    ordered = sorted(values)
    position = (len(ordered) - 1) * fraction
    lower = int(position)
    upper = min(lower + 1, len(ordered) - 1)
    return ordered[lower] + (ordered[upper] - ordered[lower]) * (position - lower)


def summary(values, seconds):
    return {
        "count": len(values),
        "seconds": round(seconds, 3),
        "throughput_per_second": round(len(values) / seconds, 2) if seconds else 0.0,
        "p50_ms": round(percentile(values, 0.50) * 1000, 2),
        "p95_ms": round(percentile(values, 0.95) * 1000, 2),
        "p99_ms": round(percentile(values, 0.99) * 1000, 2),
        "max_ms": round(max(values) * 1000, 2) if values else 0.0,
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", required=True)
    parser.add_argument("--token", required=True)
    parser.add_argument("--files", type=int, default=10000)
    parser.add_argument("--updates", type=int, default=1000)
    parser.add_argument("--writes-concurrency", type=int, default=4)
    parser.add_argument("--updates-concurrency", type=int, default=16)
    parser.add_argument("--searches", type=int, default=20)
    parser.add_argument("--search-concurrency", type=int, default=4)
    parser.add_argument("--seed", type=int, default=42)
    parser.add_argument("--report")
    args = parser.parse_args()
    base = args.url.rstrip("/")
    run = os.urandom(6).hex()
    random.seed(args.seed)

    code, space_body, _ = call("POST", base + "/v2/spaces", args.token,
                               {"request_id": "perf-%s-space" % run,
                                "name": "perf baseline %s" % run, "mode": "free"})
    if code != 201:
        print("create space failed: %s %s" % (code, space_body), file=sys.stderr)
        return 1
    space = space_body["id"]
    print("space=%s files=%d updates=%d" % (space, args.files, args.updates))

    names = []
    bodies = []
    for i in range(args.files):
        if i % 2 == 0:
            names.append("doc-%05d-中文.md" % i)
            bodies.append(("第%d份文档，中文内容 mixed english body。"
                           "关键词 alpha%d 与 beta。\n" % (i, i)).encode())
        else:
            names.append("doc-%05d-english.md" % i)
            bodies.append(("document %d with English content and 中文正文。"
                           "keyword gamma%d and delta.\n" % (i, i)).encode())

    versions = [None] * args.files
    write_latencies = []
    write_errors = []

    def write_one(i):
        payload = {
            "request_id": "perf-%s-w-%d" % (run, i),
            "path": "/" + names[i],
            "data_base64": base64.b64encode(bodies[i]).decode(),
        }
        status, body, elapsed = call("POST", base + "/v2/spaces/%s/writes" % space, args.token, payload)
        if status == 201:
            versions[i] = body["version_id"]
            return elapsed
        write_errors.append({"index": i, "status": status, "body": body})
        return None

    start = time.perf_counter()
    with ThreadPoolExecutor(max_workers=args.writes_concurrency) as pool:
        write_latencies = [value for value in pool.map(write_one, range(args.files)) if value is not None]
    write_seconds = time.perf_counter() - start

    update_indexes = random.sample(range(args.files), min(args.updates, args.files))
    update_latencies = []
    update_errors = []

    # Resolve file ids in one listing pass rather than one extra request per update.
    entries = []
    cursor = None
    while True:
        query = {"limit": 200}
        if cursor:
            query["cursor"] = cursor
        status, page, _ = call("GET", base + "/v2/spaces/%s/entries?%s" %
                               (space, urllib.parse.urlencode(query)), args.token)
        if status != 200:
            print("entry listing failed: %s %s" % (status, page), file=sys.stderr)
            return 1
        entries.extend(page["entries"])
        cursor = page.get("next_cursor")
        if not cursor:
            break
    file_ids = {}
    for entry in entries:
        if entry.get("kind") == "file" and entry.get("file"):
            file_ids[entry["path"]] = entry["id"]

    def update_real(i):
        path = "/" + names[i]
        file_id = file_ids.get(path)
        if not file_id:
            update_errors.append({"index": i, "status": 0, "body": "no file id for " + path})
            return None
        payload = {
            "request_id": "perf-%s-u-%d" % (run, i),
            "file_id": file_id,
            "base_version": versions[i],
            "data_base64": base64.b64encode(("updated 第%d版 history text.\n" % i).encode()).decode(),
        }
        status, body, elapsed = call("POST", base + "/v2/spaces/%s/writes" % space, args.token, payload)
        if status != 200:
            update_errors.append({"index": i, "status": status, "body": body})
            return None
        return elapsed

    start = time.perf_counter()
    with ThreadPoolExecutor(max_workers=args.updates_concurrency) as pool:
        update_latencies = [value for value in pool.map(update_real, update_indexes) if value is not None]
    update_seconds = time.perf_counter() - start

    queries = ["中文", "english", "keyword", "文档", "alpha", "中"]
    search_rows = {q: [] for q in queries}
    search_hits = {q: [] for q in queries}
    search_errors = []
    search_tasks = []
    for query in queries:
        for _ in range(args.searches):
            search_tasks.append(query)
    random.shuffle(search_tasks)

    def search_one(query):
        target = base + "/v2/spaces/%s/search?%s" % (space, urllib.parse.urlencode({"q": query, "limit": 20}))
        status, body, elapsed = call("GET", target, args.token)
        if status != 200:
            search_errors.append({"query": query, "status": status, "body": body})
            return query, None
        search_hits[query].append(len(body.get("hits") or []))
        return query, elapsed

    start = time.perf_counter()
    with ThreadPoolExecutor(max_workers=args.search_concurrency) as pool:
        for query, elapsed in pool.map(search_one, search_tasks):
            if elapsed is not None:
                search_rows[query].append(elapsed)
    search_seconds = time.perf_counter() - start

    report = {
        "environment": {
            "platform": platform.platform(),
            "machine": platform.machine(),
            "python": platform.python_version(),
            "cpu_count": os.cpu_count(),
            "seed": args.seed,
        },
        "space": space,
        "data": {
            "files": args.files,
            "updates": len(update_indexes),
            "searches_per_query": args.searches,
            "queries": queries,
        },
        "write": dict(summary(write_latencies, write_seconds),
                      concurrency=args.writes_concurrency, errors=len(write_errors)),
        "update": dict(summary(update_latencies, update_seconds),
                       concurrency=args.updates_concurrency, errors=len(update_errors)),
        "search": {
            "concurrency": args.search_concurrency,
            "errors": len(search_errors),
            "by_query": {
                query: {
                    **{key: value for key, value in summary(
                        search_rows[query],
                        sum(search_rows[query]) / max(1, args.search_concurrency),
                    ).items() if key in ("count", "p50_ms", "p95_ms", "p99_ms", "max_ms")},
                    "mean_hits": round(statistics.mean(search_hits[query]), 2)
                    if search_hits[query] else 0.0,
                }
                for query in queries
            },
        },
        "error_samples": (write_errors[:3] + update_errors[:3] + search_errors[:3]),
    }
    text = json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True)
    print(text)
    if args.report:
        with open(args.report, "w", encoding="utf-8") as handle:
            handle.write(text + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
