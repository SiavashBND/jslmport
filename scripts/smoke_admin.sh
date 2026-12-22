#!/usr/bin/env bash
# Admin panel smoke test (see smoke_admin.py). Needs python3 with requests and pyotp.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
python3 -c 'import requests, pyotp' 2>/dev/null || { echo "smoke_admin: pip install requests pyotp" >&2; exit 1; }
exec python3 "$here/smoke_admin.py"
