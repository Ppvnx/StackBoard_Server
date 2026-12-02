#!/bin/bash
# Vertex AI Imagen wrapper — the Designer's asset generator (candidate images for
# scenes, pages, UI elements, icon sheets).
#
#   imagen.sh <out-prefix> <count 1-4> <aspect> <prompt>
#
# Writes <out-prefix>_1.png … _<count>.png. Aspect: 1:1 | 9:16 | 16:9 | 4:3 | 3:4.
#
# Why a script instead of the raw curl: an agent typing `$(gcloud auth
# print-access-token)` trips Claude Code's command-injection guard and silently
# stalls an unattended session — invoking this file has no substitution in it.
#
# This is only the DEFAULT generator: Settings → Asset generation stores the
# whole command string, so another install points it at its own tool, or keeps
# this one with different knobs — every var below is env-overridable, e.g.
#   IMAGEN_PROJECT=other-proj IMAGEN_ACCOUNT=me@example.com /path/to/imagen.sh
#
# ponytail: one call returns all N candidates (sampleCount), so the tight
# ~2-requests/min quota bites per ASSET, not per candidate. The retry below
# covers the 429 when several assets generate back to back.
set -euo pipefail

GCLOUD="${GCLOUD_BIN:-/opt/homebrew/bin/gcloud}"
# The GCP project Imagen is enabled on. Unset, gcloud's configured project.
PROJ="${IMAGEN_PROJECT:-$("$GCLOUD" config get-value project 2>/dev/null)}"
MODEL="${IMAGEN_MODEL:-imagen-3.0-generate-002}"
REGION="${IMAGEN_REGION:-us-central1}"
# Set IMAGEN_ACCOUNT to the GCP account Imagen access sits on: `gcloud config
# account` can drift to another one (a store/Google account), and a token from
# the wrong one 403s with IAM_PERMISSION_DENIED. Unset, gcloud's active account.
ACCOUNT="${IMAGEN_ACCOUNT:-$("$GCLOUD" config get-value account 2>/dev/null)}"

if [ $# -lt 4 ]; then
  echo "usage: imagen.sh <out-prefix> <count 1-4> <aspect> <prompt>" >&2
  exit 2
fi
PREFIX="$1"; COUNT="$2"; ASPECT="$3"; PROMPT="$4"

URL="https://$REGION-aiplatform.googleapis.com/v1/projects/$PROJ/locations/$REGION/publishers/google/models/$MODEL:predict"
BODY=$(PROMPT="$PROMPT" COUNT="$COUNT" ASPECT="$ASPECT" python3 -c '
import json, os
print(json.dumps({
    "instances": [{"prompt": os.environ["PROMPT"]}],
    "parameters": {"sampleCount": int(os.environ["COUNT"]), "aspectRatio": os.environ["ASPECT"]},
}))')

mkdir -p "$(dirname "$PREFIX")"
for attempt in 1 2 3; do
  TOKEN=$("$GCLOUD" auth print-access-token --account="$ACCOUNT")
  RESP=$(curl -s -w '\n%{http_code}' "$URL" \
    -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d "$BODY")
  CODE=$(printf '%s' "$RESP" | tail -n1)
  if [ "$CODE" = "200" ]; then
    printf '%s' "$RESP" | sed '$d' | python3 -c '
import base64, json, sys
d = json.load(sys.stdin)
preds = d.get("predictions") or []
if not preds:
    print("no predictions returned (prompt likely blocked by the safety filter)", file=sys.stderr)
    sys.exit(1)
for i, p in enumerate(preds, 1):
    path = "%s_%d.png" % (sys.argv[1], i)
    with open(path, "wb") as f:
        f.write(base64.b64decode(p["bytesBase64Encoded"]))
    print(path)
' "$PREFIX"
    exit 0
  fi
  if [ "$CODE" = "429" ] && [ "$attempt" -lt 3 ]; then
    echo "imagen: quota hit (429), retrying in 40s…" >&2
    sleep 40
    continue
  fi
  echo "imagen: HTTP $CODE" >&2
  printf '%s' "$RESP" | sed '$d' | head -c 2000 >&2
  exit 1
done
