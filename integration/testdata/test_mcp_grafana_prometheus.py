#!/usr/bin/env python3

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

"""Restore metadata omitted by the OpenMetrics block importer."""

import http.server
import json
import pathlib
import sys
import urllib.error
import urllib.parse
import urllib.request


class MetadataProxy(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.proxy()

    def do_POST(self):
        self.proxy(self.rfile.read(int(self.headers.get("Content-Length", "0"))))

    def proxy(self, body=None):
        path = urllib.parse.urlsplit(self.path)
        if path.path == "/api/v1/metadata":
            name = urllib.parse.parse_qs(path.query).get("metric", [""])[0]
            if name == "mcp_counter_total":
                data = {name: [{"type": "counter", "unit": "bytes", "help": "Test counter"}]}
                self.respond(200, json.dumps({"status": "success", "data": data}).encode())
                return

        request = urllib.request.Request(
            sys.argv[1] + self.path,
            data=body,
            headers={"Content-Type": self.headers.get("Content-Type", "")},
            method=self.command,
        )
        try:
            with urllib.request.urlopen(request, timeout=65) as response:
                self.respond(response.status, response.read())
        except urllib.error.HTTPError as response:
            with response:
                self.respond(response.code, response.read())

    def respond(self, status, data):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


with http.server.ThreadingHTTPServer(("127.0.0.1", 0), MetadataProxy) as server:
    pathlib.Path(sys.argv[2]).write_text(str(server.server_port))
    server.serve_forever()
