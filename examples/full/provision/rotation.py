#!/usr/bin/env python3
"""The finish check of INTERNAL_SERVICE_SECRET: `secrets rotate INTERNAL_SERVICE_SECRET --finish`
runs it before it drops the previous value.

By its exit status: 0 nothing needs the previous value, 2 unknown, any other still needed. The last
line it writes on standard error is what the refusal shows the operator.
"""
import json
import os
import sys
import urllib.request

api = os.environ.get("API_URL") or "http://api:9090"
req = urllib.request.Request(f"{api}/api/v1/rotation", headers={"Authorization": "Bearer " + os.environ["INTERNAL_SERVICE_SECRET"]})
try:
    with urllib.request.urlopen(req, timeout=30) as r:
        left = json.load(r)["left"]
except (OSError, ValueError, KeyError) as e:
    print(f"the api at {api} did not say what is left: {e}", file=sys.stderr)
    sys.exit(2)
if left:
    sys.exit(f"{left} events are still sealed with the previous value")
