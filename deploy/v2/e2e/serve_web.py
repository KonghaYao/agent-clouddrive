#!/usr/bin/env python3
"""Serve the built CloudDrive Web app under /drive/ for local e2e.

This is a static host for web/dist. It is not part of the production gateway;
production serves the same files at /drive/ behind the gateway.
"""
from __future__ import annotations

import argparse
import http.server
import mimetypes
import os
import socketserver
from pathlib import Path
import posixpath
import urllib.parse


class Handler(http.server.BaseHTTPRequestHandler):
    root: Path

    def log_message(self, *_args):  # keep request paths and cookies out of logs
        return

    def do_HEAD(self):
        self.serve(send_body=False)

    def do_GET(self):
        self.serve(send_body=True)

    def serve(self, send_body: bool):
        path = urllib.parse.urlsplit(self.path).path
        if path == "/healthz":
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.end_headers()
            if send_body:
                self.wfile.write(b"ok")
            return
        if not path.startswith("/drive/"):
            self.send_response(404)
            self.end_headers()
            return
        relative = posixpath.normpath("/" + path[len("/drive/"):]).lstrip("/")
        target = (self.root / relative).resolve()
        try:
            target.relative_to(self.root)
        except ValueError:
            self.send_response(404)
            self.end_headers()
            return
        if not target.is_file():
            target = self.root / "index.html"
        if not target.is_file():
            self.send_response(404)
            self.end_headers()
            return
        body = target.read_bytes()
        content_type = mimetypes.guess_type(str(target))[0] or "application/octet-stream"
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Referrer-Policy", "no-referrer")
        self.end_headers()
        if send_body:
            self.wfile.write(body)


class Server(http.server.ThreadingHTTPServer):
    # HTTPServer.server_bind calls socket.getfqdn(), which can block for a
    # minute on macOS when reverse DNS is unavailable. The e2e only needs the
    # loopback address, so keep the bind path deterministic.
    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        host, port = self.server_address[:2]
        self.server_name = host
        self.server_port = port


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[3] / "web" / "dist")
    parser.add_argument("--bind", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=5173)
    args = parser.parse_args()
    root = args.root.resolve()
    if not (root / "index.html").is_file():
        raise SystemExit("web/dist is missing; run npm --prefix web run build first")
    Handler.root = root
    server = Server((args.bind, args.port), Handler)
    server.serve_forever()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
