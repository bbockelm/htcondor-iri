"""A local issuer of AmSC Keycard-shaped JWTs, for tests only.

Serves:
  GET  /.well-known/openid-configuration
  GET  /jwks.json
  GET  /token?sub=...&amsc_project_context=...&lifetime=...&aud=...
  POST /token  (JSON object of claims; merged over the defaults)

Every token is RS256-signed with a key generated at startup (or loaded from
ISSUER_KEY_FILE), and carries iss, aud, sub, amsc_project_context, jti, iat,
nbf and exp. Tokens are minted for anyone who asks: bind it to loopback or a
private network only.

Environment:
  ISSUER_URL       the iss claim (default https://issuer.iri-harness.test)
  ISSUER_AUDIENCE  default aud (required)
  ISSUER_LISTEN    host:port (default 0.0.0.0:8080)
  ISSUER_KEY_FILE  optional PEM private key; generated (and written there) if missing
"""
import hashlib
import json
import os
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

import jwt
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from jwt.algorithms import RSAAlgorithm

ISSUER = os.environ.get("ISSUER_URL", "https://issuer.iri-harness.test")
AUDIENCE = os.environ["ISSUER_AUDIENCE"]
HOST, _, PORT = os.environ.get("ISSUER_LISTEN", "0.0.0.0:8080").rpartition(":")
KEY_FILE = os.environ.get("ISSUER_KEY_FILE", "")


def _load_key():
    if KEY_FILE and os.path.exists(KEY_FILE):
        with open(KEY_FILE, "rb") as fh:
            return serialization.load_pem_private_key(fh.read(), password=None)
    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    if KEY_FILE:
        fd = os.open(KEY_FILE, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as fh:
            fh.write(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    return key


KEY = _load_key()
JWK = json.loads(RSAAlgorithm.to_jwk(KEY.public_key()))
KID = hashlib.sha256(JWK["n"].encode()).hexdigest()[:16]
JWK.update({"kid": KID, "alg": "RS256", "use": "sig"})


def mint(overrides: dict) -> str:
    now = int(time.time())
    lifetime = int(overrides.pop("lifetime", 3600))
    claims = {
        "iss": ISSUER,
        "aud": AUDIENCE,
        "sub": "iri-harness-user",
        "amsc_project_context": "interactive",
        "jti": str(uuid.uuid4()),
        "iat": now,
        "nbf": now,
        "exp": now + lifetime,
    }
    claims.update({k: v for k, v in overrides.items() if v is not None})
    return jwt.encode(claims, KEY, algorithm="RS256", headers={"kid": KID})


class Handler(BaseHTTPRequestHandler):
    def _send(self, code: int, body, ctype="application/json"):
        data = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):  # noqa: N802
        url = urlsplit(self.path)
        if url.path == "/.well-known/openid-configuration":
            base = f"http://{self.headers.get('Host')}"
            self._send(200, {
                "issuer": ISSUER,
                "jwks_uri": f"{base}/jwks.json",
                "id_token_signing_alg_values_supported": ["RS256"],
            })
        elif url.path == "/jwks.json":
            self._send(200, {"keys": [JWK]})
        elif url.path == "/token":
            q = {k: v[-1] for k, v in parse_qs(url.query).items()}
            self._send(200, mint(q).encode(), "text/plain")
        elif url.path == "/healthz":
            self._send(200, {"ok": True})
        else:
            self._send(404, {"detail": "not found"})

    def do_POST(self):  # noqa: N802
        if urlsplit(self.path).path != "/token":
            self._send(404, {"detail": "not found"})
            return
        length = int(self.headers.get("Content-Length") or 0)
        try:
            claims = json.loads(self.rfile.read(length) or b"{}")
            if not isinstance(claims, dict):
                raise ValueError("body must be a JSON object")
        except ValueError as exc:
            self._send(400, {"detail": str(exc)})
            return
        self._send(200, mint(claims).encode(), "text/plain")

    def log_message(self, fmt, *args):
        print(f"issuer: {self.address_string()} {fmt % args}", flush=True)


if __name__ == "__main__":
    print(f"issuer: iss={ISSUER} aud={AUDIENCE} kid={KID} listening on {HOST}:{PORT}", flush=True)
    ThreadingHTTPServer((HOST, int(PORT)), Handler).serve_forever()
