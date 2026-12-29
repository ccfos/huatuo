# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

"""HTTP Node fixture for the apiserver Job protocol test."""

import json
import sys
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

OPERATION_PREFIX = "/v1/operations/"


class Node(BaseHTTPRequestHandler):
    def operation(self, status, request_id, phase):
        mode, created = jobs[request_id]
        operation = dict(request_id=request_id, kind="profiling", created_at=created,
                         status="pending" if phase == "start" else "terminal")
        if mode == phase:
            operation["status"] = "running"  # Missing started_at.
        if mode == f"{phase}-kind":
            operation["kind"] = "tracing"
        if mode == "stop-kind" and phase != "stop":
            operation.update(status="running", started_at=created)
        if operation["status"] == "terminal":
            operation["terminal"] = {"outcome": "completed"}
            if mode == "zero-finish":
                operation["finished_at"] = "0001-01-01T00:00:00Z"
            elif mode == "null-finish":
                operation["finished_at"] = None
            elif mode == "node-failed":
                operation["terminal"] = dict(outcome="failed", reason="execution_timed_out",
                                             message="collector exceeded its deadline")
        body = json.dumps({"data": operation}).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        if self.path.startswith(OPERATION_PREFIX) and self.path.endswith("/stop"):
            request_id = self.path[len(OPERATION_PREFIX):-len("/stop")]
            if request_id in jobs:
                self.operation(200, request_id, "stop")
            else:
                self.send_error(404)
            return
        if self.path != "/v1/operations":
            self.send_error(404)
            return
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        request_id = request["request_id"]
        mode = (directory / "node-mode").read_text().strip()
        jobs[request_id] = mode, datetime.now(timezone.utc).isoformat()
        (directory / f"start-{request_id}.json").write_text(json.dumps(request))
        self.operation(202, request_id, "start")

    def do_GET(self):
        if not self.path.startswith(OPERATION_PREFIX):
            self.send_error(404)
            return
        request_id = self.path[len(OPERATION_PREFIX):]
        if request_id not in jobs:
            self.send_error(404)
            return
        self.operation(200, request_id, "poll")


directory = Path(sys.argv[2])
jobs = {}
with HTTPServer(("127.0.0.1", int(sys.argv[1])), Node) as server:
    server.serve_forever()
