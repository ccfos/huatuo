#!/usr/bin/env python3
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

"""Serve the kubelet endpoints needed to discover the two IO writers."""

import http.server
import os
import ssl
import sys


class KubeletHandler(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        if self.path in ("/pods", "/configz"):
            super().do_GET()
        else:
            self.send_error(404)


os.chdir(sys.argv[1])
with http.server.HTTPServer(("127.0.0.1", 0), KubeletHandler) as server:
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain("cert.pem", "key.pem")
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    with open("port", "w") as port:
        print(server.server_port, file=port)
    server.serve_forever()
