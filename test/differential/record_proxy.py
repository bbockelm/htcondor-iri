"""A recording HTTP reverse proxy for the client harness.

  record_proxy.py --target BASE_URL --out EXCHANGES.jsonl --port-file FILE [--listen 127.0.0.1:0]

Forwards every request to BASE_URL (scheme://host[:port], no path) and appends
one JSON object per exchange to EXCHANGES.jsonl:

  {"seq", "ts", "method", "path", "query", "step", "req_headers", "req_body",
   "status", "resp_headers", "resp_body", "ms"}

Authorization values are replaced by "<redacted>". JSON bodies are stored
parsed; other bodies as text (truncated to 64 KiB). A runner may label a
request with the X-Harness-Step header; it is recorded as "step" and not
forwarded. The listening port is written to --port-file once the socket is
bound, so callers wait on that file rather than sleeping.

Responses that carry absolute links to the target are passed through
unchanged; a client that follows them talks to the target directly, not
through the proxy.
"""
import argparse
import http.client
import json
import os
import ssl
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

HOP_BY_HOP = {"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers",
              "transfer-encoding", "upgrade", "host", "content-length", "accept-encoding"}
MAX_TEXT = 64 * 1024

ap = argparse.ArgumentParser()
ap.add_argument("--target", required=True)
ap.add_argument("--out", required=True)
ap.add_argument("--port-file", required=True)
ap.add_argument("--listen", default="127.0.0.1:0")
ap.add_argument("--insecure", action="store_true", help="do not verify the target's TLS certificate")
args = ap.parse_args()

target = urlsplit(args.target)
if target.path not in ("", "/"):
    raise SystemExit("record_proxy: --target must have no path")
lock = threading.Lock()
seq = 0
out = open(args.out, "a", encoding="utf-8")  # noqa: SIM115 - lives for the process


def decode_body(raw: bytes, ctype: str):
    if not raw:
        return None
    if "json" in (ctype or ""):
        try:
            return json.loads(raw)
        except ValueError:
            pass
    text = raw[:MAX_TEXT].decode("utf-8", errors="replace")
    return {"_text": text, "_truncated": len(raw) > MAX_TEXT}


def connect():
    if target.scheme == "https":
        ctx = ssl._create_unverified_context() if args.insecure else ssl.create_default_context()  # noqa: S323
        return http.client.HTTPSConnection(target.hostname, target.port or 443, timeout=300, context=ctx)
    return http.client.HTTPConnection(target.hostname, target.port or 80, timeout=300)


class Proxy(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _forward(self):
        global seq
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        step = self.headers.get("X-Harness-Step")
        fwd = {k: v for k, v in self.headers.items() if k.lower() not in HOP_BY_HOP and k.lower() != "x-harness-step"}
        fwd["Host"] = target.netloc
        start = time.monotonic()
        try:
            status, reason, rheaders, data = self._roundtrip(fwd, body)
        except OSError as exc:
            self._drop_upstream()
            status, reason, rheaders = 502, "Bad Gateway", [("Content-Type", "application/json")]
            data = json.dumps({"record_proxy_error": str(exc)}).encode()
        ms = round((time.monotonic() - start) * 1000, 1)

        self.send_response(status, reason)
        for k, v in rheaders:
            if k.lower() not in HOP_BY_HOP:
                self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

        path, _, query = self.path.partition("?")
        req_headers = {k.lower(): ("<redacted>" if k.lower() == "authorization" else v) for k, v in self.headers.items()
                       if k.lower() not in ("host", "content-length", "x-harness-step")}
        resp_headers = {k.lower(): v for k, v in rheaders if k.lower() not in ("date", "server", "content-length")}
        with lock:
            seq += 1
            rec = {
                "seq": seq, "ts": time.time(), "method": self.command, "path": path, "query": query or None,
                "step": step, "req_headers": req_headers,
                "req_body": decode_body(body, self.headers.get("Content-Type", "")),
                "status": status, "resp_headers": resp_headers,
                "resp_body": decode_body(data, dict((k.lower(), v) for k, v in rheaders).get("content-type", "")),
                "ms": ms,
            }
            out.write(json.dumps(rec, sort_keys=True) + "\n")
            out.flush()

    # One upstream connection per client connection, kept alive: a fuzzer's
    # thousands of requests each on a new TCP connection exhaust Docker
    # Desktop's port forwarding, after which every connection is reset.
    upstream = None

    def _drop_upstream(self):
        if self.upstream is not None:
            self.upstream.close()
            self.upstream = None

    def _roundtrip(self, fwd, body):
        # A kept-alive connection the server closed while idle fails before
        # any response; retry that once on a new connection.
        for attempt in (0, 1):
            reused = self.upstream is not None
            if not reused:
                self.upstream = connect()
            try:
                self.upstream.request(self.command, self.path, body=body or None, headers=fwd)
                resp = self.upstream.getresponse()
                data = resp.read()
            except (http.client.RemoteDisconnected, BrokenPipeError, ConnectionResetError):
                self._drop_upstream()
                if reused and attempt == 0:
                    continue
                raise
            if resp.will_close:
                self._drop_upstream()
            return resp.status, resp.reason, resp.getheaders(), data
        raise OSError("unreachable")

    def finish(self):
        self._drop_upstream()
        super().finish()

    def __getattr__(self, name):
        # Forward every method (fuzzers send TRACE and friends), not just the common ones.
        if name.startswith("do_"):
            return self._forward
        raise AttributeError(name)

    def log_message(self, fmt, *a):
        pass


host, _, port = args.listen.rpartition(":")
server = ThreadingHTTPServer((host, int(port)), Proxy)
tmp = args.port_file + ".tmp"
with open(tmp, "w", encoding="utf-8") as fh:
    fh.write(str(server.server_address[1]))
os.replace(tmp, args.port_file)
server.serve_forever()
