"""The program of the throwaway agent tasks of hack/secrets-engine-live.sh.

It sends one request with a placeholder header, as each program in a sandbox does. It
prints the status of the answer, and the SHA-256 of each environment variable, so the
check can prove that no variable holds the key.
"""

import hashlib
import os
import sys
import urllib.error
import urllib.request

for name, value in sorted(os.environ.items()):
    print("env sha256", name, hashlib.sha256(os.fsencode(value)).hexdigest(), flush=True)
request = urllib.request.Request(sys.argv[1], data=b"{}", headers={"Authorization": "Bearer " + os.environ["LIVE_KEY"]})
try:
    with urllib.request.urlopen(request, timeout=30) as answer:
        print("call status", answer.status, flush=True)
except urllib.error.HTTPError as error:
    sys.exit(f"call status {error.code}")
except OSError as error:
    sys.exit(f"call failed: {type(error).__name__}")
