#!/bin/sh
# Host-side job starter (runs on the ephemeral VM, not in the container).
set -u
mkdir -p /work
chmod 777 /work

# Always leave an exitcode file so the orchestrator never waits in vain.
finish() {
  code=$?
  [ -f /work/exitcode ] || echo "$code" > /work/exitcode
  exit "$code"
}
trap finish EXIT

IMDS=http://169.254.169.254/opc/v2/instance/metadata
# IMDS can lag behind network-online at boot; retry for up to ~2 minutes.
meta() {
  i=0
  while [ $i -lt 30 ]; do
    if out=$(curl -fsS --max-time 5 -H "Authorization: Bearer Oracle" "$IMDS/$1" 2>/dev/null); then
      printf '%s' "$out"
      return 0
    fi
    i=$((i+1))
    sleep 4
  done
  echo "IMDS unreachable for key $1" >&2
  return 1
}

JOB_ID=$(meta job_id) || exit 7
WORKER_IMAGE=$(meta worker_image) || exit 7

# Pull with instance-principal credential helper; fall back to the cached image
# baked into the golden image if the pull fails.
if ! docker pull "$WORKER_IMAGE"; then
  echo "pull failed, using cached image" >&2
  WORKER_IMAGE=$(docker images --format '{{.Repository}}:{{.Tag}}' | grep 'ffmpeg-worker' | head -1)
fi

docker run --rm --name ffmpeg-job \
  --network host \
  -v /work:/work \
  -e JOB_ID="$JOB_ID" \
  -e OS_BUCKET="$(meta os_bucket)" \
  -e INPUT_OBJECT="$(meta input_object)" \
  -e OUTPUT_OBJECT="$(meta output_object)" \
  -e JOB_OBJECT="$(meta job_object)" \
  -e OS_NAMESPACE="$(meta os_namespace)" \
  -e OS_COMPARTMENT="$(meta os_compartment)" \
  -e OS_REGION="$(meta os_region)" \
  "$WORKER_IMAGE"
