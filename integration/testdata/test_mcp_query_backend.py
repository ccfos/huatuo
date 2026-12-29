#!/usr/bin/env python3

# Copyright 2026 The HuaTuo Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Supply deterministic query responses to the MCP service test."""

import http.server
import json
import pathlib
import socketserver
import sys
import urllib.parse


DIAGNOSTICS = "private-backend-diagnostics: http://backend.invalid/private-index"


class QueryHandler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        request = urllib.parse.urlsplit(self.path)
        params = urllib.parse.parse_qs(request.query)
        mode = pathlib.Path(sys.argv[1]).read_text().strip()
        status = 200
        if request.path == "/":
            payload = {"version": {"number": "8.15.5"}}
        elif request.path == "/ready":
            payload = {"status": "ready"}
        elif request.path == "/api/v1/metadata":
            payload = {"status": "success", "data": {}}
        elif (
            mode in ("change_series_timeout", "change_screen_missing")
            and request.path == "/api/v1/query"
        ):
            expression = params["query"][0]
            function = expression.split("_over_time(", 1)[0]
            count = "1" if mode == "change_screen_missing" else "8"
            value = {
                "min": "10", "max": "50", "avg": "30", "stddev": "20", "count": count
            }[function]
            payload = {
                "status": "success",
                "data": {
                    "resultType": "vector",
                    "result": [
                        {
                            "metric": {"region": "test", "hostname": "node-a", "cpu": "0"},
                            "value": [float(params["time"][0]), value],
                        }
                    ],
                },
            }
        elif (
            mode == "partial" and "mcp_fault" not in params.get("query", [""])[0]
        ) or mode in ("budget", "merged", "comparison"):
            count = 2 if mode == "budget" else 1
            expression = params.get("query", [""])[0]
            timestamp = float(params.get("start", params.get("time", ["0"]))[0])
            matrix = request.path == "/api/v1/query_range"
            payload = {
                "status": "success",
                "data": {
                    "resultType": "matrix" if matrix else "vector",
                    "result": [
                        {
                            "metric": {
                                "__name__": (
                                    "mcp_other" if "mcp_other" in expression else "mcp_value"
                                ),
                                "region": "test",
                                "hostname": "node-a",
                                "cpu": (
                                    str(timestamp) if mode == "comparison" else str(i)
                                ),
                            },
                            ("values" if matrix else "value"): (
                                [[timestamp, "1"]] if matrix else [timestamp, "1"]
                            ),
                        }
                        for i in range(count)
                    ],
                },
            }
        else:
            status = 403 if mode == "denied" else 422
            payload = {
                "status": "error",
                "errorType": "execution" if mode == "failure" else "timeout",
                "error": DIAGNOSTICS,
            }
        self.respond(status, payload)

    def do_POST(self):
        # Read request bodies so the fixture also works with persistent clients.
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        request = urllib.parse.urlsplit(self.path)
        if request.path.startswith("/api/v1/"):
            # The Prometheus SDK can send the same parameters as a form POST.
            self.path += ("&" if "?" in self.path else "?") + body.decode()
            self.do_GET()
            return
        mode = pathlib.Path(sys.argv[1]).read_text().strip()
        status = 200
        if mode in ("es_window", "es_denied", "es_failure"):
            status = 403 if mode == "es_denied" else 400
            error_type = {
                "es_window": "illegal_argument_exception",
                "es_denied": "security_exception",
                "es_failure": "parsing_exception",
            }[mode]
            reason = DIAGNOSTICS
            if mode == "es_window":
                reason = "Result window is too large; index.max_result_window " + reason
            payload = {
                "error": {"type": error_type, "reason": reason},
                "status": status,
            }
        else:
            failed = mode in ("es_timeout_shard", "es_partial")
            shards = {
                "total": 2,
                "successful": 1 if failed else 2,
                "failed": int(failed),
            }
            if failed:
                shards["failures"] = [
                    {
                        "index": "private-index",
                        "shard": 0,
                        "reason": {
                            "type": "query_phase_execution_exception",
                            "reason": DIAGNOSTICS,
                        },
                    }
                ]
            tracer_data = {"type": "block_error"}
            if mode == "es_json":
                tracer_data = {
                    "counter": 10**399,
                    "sources": ["device-a"],
                    "completeness": {"status": "observed"},
                }
            elif mode == "es_json_null":
                tracer_data = None
            payload = {
                "_scroll_id": "fixture-scroll",
                "timed_out": mode in ("es_timeout", "es_timeout_shard", "es_partial"),
                "_shards": shards,
                "hits": {
                    "hits": [
                        {
                            "_id": name,
                            "_source": {
                                "region": "test",
                                "hostname": "node-a",
                                "tracer_task_id": name,
                                "tracer_id": name,
                                "tracer_type": "event",
                                "tracer_name": "blk_device_health",
                                "observed_timestamp": "2025-01-01T00:01:00Z",
                                "uploaded_timestamp": "2025-01-01T00:01:00Z",
                                "tracer_data": tracer_data,
                            },
                        }
                        for name in ("eventa00000000000000", "eventb00000000000000")
                        if mode in ("es_page", "es_partial", "es_json", "es_json_null")
                        and request.path != "/_search/scroll"
                    ]
                },
            }
        self.respond(status, payload)

    def do_DELETE(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.respond(200, {"succeeded": True, "num_freed": 1})

    def respond(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class QueryServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    # EL8's system Python 3.6 predates ThreadingHTTPServer.
    daemon_threads = True


with QueryServer(("127.0.0.1", 0), QueryHandler) as server:
    pathlib.Path(sys.argv[2]).write_text(str(server.server_port))
    server.serve_forever()
