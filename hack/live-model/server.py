"""The throwaway model server of hack/secrets-engine-live.sh.

It answers each chat completion with one fixed text. For each call it prints the
SHA-256 of the key that it got, and never the key.
"""

import hashlib
import http.server
import json


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        key = self.headers.get("Authorization", "").removeprefix("Bearer ")
        print("key sha256", hashlib.sha256(key.encode("latin-1")).hexdigest() if key else "none", flush=True)
        answer = {
            "choices": [{"index": 0, "delta": {"content": "The live check works."}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 1, "completion_tokens": 1},
        }
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.wfile.write(f"data: {json.dumps(answer)}\n\ndata: [DONE]\n\n".encode())

    def do_GET(self):
        self.send_response(200)
        self.end_headers()

    def log_message(self, *args):
        """Prints no line for a request."""


http.server.ThreadingHTTPServer(("", 8080), Handler).serve_forever()
