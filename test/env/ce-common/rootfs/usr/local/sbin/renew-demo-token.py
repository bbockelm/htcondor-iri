#!/usr/bin/python3
# Mint a demo.scitokens.org token for `sub` (default: the calling user), as
# htcondor-ce's development container does. Needs network access.
import json, os, pwd, sys, time
from urllib import request

sub = sys.argv[1] if len(sys.argv) > 1 else pwd.getpwuid(os.geteuid()).pw_name
payload = {"aud": "ANY", "ver": "scitokens:2.0", "scope": "condor:/READ condor:/WRITE",
           "exp": int(time.time() + 3600 * 8), "sub": sub}
req = request.Request("https://demo.scitokens.org/issue",
                      data=json.dumps({"payload": payload, "algorithm": "ES256"}).encode(),
                      headers={"User-Agent": "Mozilla/5.0", "Content-Type": "application/json"})
token = request.urlopen(req).read().decode()
path = os.environ.get("BEARER_TOKEN_FILE") or f"/tmp/bt_u{os.geteuid()}"
with open(path, "w") as f:
    f.write(token)
print(path)
