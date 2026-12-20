#!/bin/bash
# Remote ffmpeg job runner (runs inside the worker container).
#
# Remote mode (default):
#   env: JOB_ID, OS_BUCKET, INPUT_OBJECT, OUTPUT_OBJECT, JOB_OBJECT (job.json in the bucket)
#   job.json: {"ffmpeg_args": ["-y", "-fix_sub_duration", "-i", "{INPUT}", ..., "{OUTPUT}"]}
#             {INPUT}/{OUTPUT} are replaced with local paths. Args are built by enc.js on the home side.
#   Object Storage auth: rclone oracleobjectstorage with instance_principal_auth
#   (config generated from env: OS_NAMESPACE, OS_COMPARTMENT, OS_REGION).
# Local mode (fallback equivalence on epg2):
#   env: MODE=local, INPUT_PATH, OUTPUT_PATH, JOB_JSON (path to job.json)
#
# Progress: ffmpeg stderr is written to /work/progress.log and echoed to stdout,
# so `docker logs -f` / `tail -f /work/progress.log` over ssh feeds the EPGStation parser.
# Exit code is written to /work/exitcode (host bind mount) before exiting with the same code.
set -u

WORK=/work
PROGRESS="$WORK/progress.log"
EXITFILE="$WORK/exitcode"

finish() {
  code=$1
  # Upload the ffmpeg log before signalling completion, so failures stay
  # diagnosable after the instance is terminated.
  if [ "${MODE:-remote}" != "local" ] && [ -n "${RCLONE:-}" ] && [ -f "$PROGRESS" ]; then
    $RCLONE copyto "$PROGRESS" "oos:${OS_BUCKET}/jobs/${JOB_ID}/ffmpeg.log" >/dev/null 2>&1 || true
  fi
  echo "$code" > "$EXITFILE"
  exit "$code"
}

MODE=${MODE:-remote}

if [ "$MODE" = "local" ]; then
  INPUT=${INPUT_PATH:?INPUT_PATH required}
  OUTPUT=${OUTPUT_PATH:?OUTPUT_PATH required}
  JOB_JSON=${JOB_JSON:?JOB_JSON required}
else
  : "${JOB_ID:?}" "${OS_BUCKET:?}" "${INPUT_OBJECT:?}" "${OUTPUT_OBJECT:?}" "${JOB_OBJECT:?}"
  : "${OS_NAMESPACE:?}" "${OS_COMPARTMENT:?}" "${OS_REGION:?}"
  mkdir -p "$WORK/rclone"
  cat > "$WORK/rclone/rclone.conf" <<EOF
[oos]
type = oracleobjectstorage
provider = instance_principal_auth
namespace = ${OS_NAMESPACE}
compartment = ${OS_COMPARTMENT}
region = ${OS_REGION}
EOF
  RCLONE="rclone --config $WORK/rclone/rclone.conf"
  INPUT="$WORK/input.ts"
  OUTPUT="$WORK/output.mp4"
  JOB_JSON="$WORK/job.json"
  echo "downloading job spec and input..."
  $RCLONE copyto "oos:${OS_BUCKET}/${JOB_OBJECT}" "$JOB_JSON" || finish 21
  $RCLONE copyto "oos:${OS_BUCKET}/${INPUT_OBJECT}" "$INPUT" \
    --oos-upload-concurrency 8 --multi-thread-streams 8 --transfers 4 || finish 22
fi

# Build argv from job.json, substituting {INPUT} / {OUTPUT} (NUL-delimited: safe for args with spaces)
ARGS_FILE="$WORK/args0"
jq -j --arg input "$INPUT" --arg output "$OUTPUT" \
  '.ffmpeg_args[] | gsub("{INPUT}"; $input) | gsub("{OUTPUT}"; $output) + "\u0000"' \
  "$JOB_JSON" > "$ARGS_FILE" || finish 23
mapfile -d '' FFMPEG_ARGS < "$ARGS_FILE"
[ "${#FFMPEG_ARGS[@]}" -gt 0 ] || finish 23

echo "ffmpeg starting: $(date -Is)"
ffmpeg "${FFMPEG_ARGS[@]}" > "$WORK/ffmpeg.stdout" 2> "$PROGRESS" &
FFPID=$!
tail -f "$PROGRESS" &
TAILPID=$!
wait $FFPID
CODE=$?
kill $TAILPID 2>/dev/null
echo "ffmpeg finished: code=$CODE $(date -Is)"
[ "$CODE" -eq 0 ] || finish "$CODE"

if [ "$MODE" != "local" ]; then
  echo "uploading output..."
  $RCLONE copyto "$OUTPUT" "oos:${OS_BUCKET}/${OUTPUT_OBJECT}" \
    --oos-upload-concurrency 8 --multi-thread-streams 8 --transfers 4 || finish 24
fi

finish 0
