#!/usr/bin/env bash
#
# mona-mcp deploy — whiteale (kvm-node-12, the head node).
#
#   deploy/whiteale/deploy.sh            build the amd64 image, roll the container
#   deploy/whiteale/deploy.sh --build    build only, no restart
#   deploy/whiteale/deploy.sh --verify   probe healthz + tools/list, change nothing
#   deploy/whiteale/deploy.sh --rollback restore the previous image
#
# Run as your NORMAL user: privileged work escalates itself per-command through
# sudo, which is the convention on this cluster (nobody logs in over ssh as
# root). See flasheic's deploy/whiteale/deploy.sh for the same shape.
#
# WHY THIS IS NOT A SLURM JOB
# --------------------------
# The repo originally carried deploy/mona-mcp.slurm. Every sbatch submission
# failed with exit code 1 and produced no output or error log, and the cause
# was never found. Rather than keep a job manager that silently does nothing,
# this deploys as a Docker container with restart=unless-stopped, which is how
# its peer flasheic-mcp runs on this host. `docker ps` shows it Up; if the host
# reboots Docker restarts it. That is the honest guarantee this script makes —
# it does NOT claim Slurm resource accounting it cannot deliver.
#
# THE THREE DEFECTS THIS SCRIPT FIXES (all observed 2026-12-08)
# ------------------------------------------------------------
#  1. ARCH. The image was built arm64 on a Mac and run on the amd64 head. The
#     Go request path worked (statically linked), but every in-container helper
#     binary died with "exec format error" — the container reported
#     `unhealthy` for 615 straight probes while /healthz answered 200. This
#     script builds --platform linux/amd64 and REFUSES to deploy an image whose
#     architecture is not amd64.
#
#  2. EXPOSURE. compose bound 0.0.0.0:8082, putting the service on every
#     interface and bypassing the vhost. Now 127.0.0.1:8082, like flasheic's
#     127.0.0.1:8181.
#
#  3. RENEWAL. The certificate was issued with the host certbot via --manual,
#     as root, so the twice-daily certbot-apptainer sweep never enumerated it
#     and it would have lapsed silently. --renew-cert moves the lineage to
#     authenticator=webroot against /var/lib/letsencrypt and hands the whole
#     /etc/letsencrypt tree back to the certbot user, which is what every other
#     lineage on this host looks like.
#
set -euo pipefail

# --- configuration -----------------------------------------------------------
OPT_DIR="${MONA_OPT:-/opt/mona-mcp}"
CONTAINER=mona-mcp
IMAGE=mona-mcp:latest
HOST_PORT=8082
CONTAINER_PORT=8080
DOMAIN=mona.mcp.metabolomics.us
PUBLIC_URL="https://${DOMAIN}"
NGINX_SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/deploy/nginx-mona-mcp.conf"
NGINX_DST=/etc/nginx/conf.d/mona-mcp.conf
# The head is x86_64; anything else must not be deployed (defect 1).
TARGET_ARCH=amd64
# uname -m reports the kernel machine name, which is x86_64 on this head, while
# the Docker and Go arch names say amd64. Comparing the two directly can never
# match, so the preflight would have died on the very host it targets — in every
# mode, including --verify and --rollback.
HOST_ARCH="$(uname -m)"

log()  { printf '==> %s\n' "$*"; }
die()  { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

# Every privileged operation escalates per-command (cluster convention).
priv() { sudo "$@"; }

# --- preflight ---------------------------------------------------------------
preflight() {
  have docker   || die "docker is not installed"
  have nginx -t || have nginx || die "nginx is not installed"
  # Build on this host so the artifact's arch matches the host by construction.
  case "${HOST_ARCH}" in
    x86_64 | amd64) ;;
    *) die "host is ${HOST_ARCH}, expected x86_64/amd64; this script builds a native image" ;;
  esac
  log "host arch ${HOST_ARCH} matches target ${TARGET_ARCH}"
  [ -f "${NGINX_SRC}" ] || die "nginx vhost source not found at ${NGINX_SRC}"
}

# --- build -------------------------------------------------------------------
# Record the image the RUNNING container is using as the rollback target.
#
# This must not be "whatever latest points at". latest is a build artifact, and
# --build moves it without restarting anything: saving latest as prev would
# record an image that was never deployed, point latest at that undeployed build,
# and then prune the image that actually served traffic on the next deploy. A
# deploy that fails its health gate does the same thing — the broken image
# becomes prev and the last good one is deleted, which is exactly when rollback
# matters most.
#
# The running container's image ID is the only fact that says what served
# traffic, so that is what gets preserved. Called only from deploy paths.
save_rollback_target() {
  local running_id prev_tag
  running_id="$(priv docker inspect "${CONTAINER}" --format '{{.Image}}' 2>/dev/null || true)"
  if [ -z "${running_id}" ]; then
    log "no running container; first deploy has nothing to roll back to"
    return 0
  fi

  # Re-tag on EVERY deploy, replacing the previous target. The point is to
  # preserve the image that was serving immediately before THIS deploy, so a
  # target left over from an earlier deploy is exactly the wrong thing to keep:
  # with an early return here, deploy 3 would roll back to image 1 instead of
  # image 2, and the last good build would be unrecoverable. Replacing is also
  # what keeps the count at one, so no prune is needed at all.
  prev_tag="${IMAGE%:*}:prev"
  # Plain `docker tag` overwrites an existing tag; docker has no --force flag
  # (confirmed against docker 29.9.1 on the host), so passing one fails the whole
  # command and the target is silently lost.
  if ! priv docker tag "${running_id}" "${prev_tag}" 2>/dev/null; then
    # The image behind the container is gone (already pruned by an earlier run).
    # Say so rather than logging a success that did not happen: a rollback target
    # that only exists in the log is worse than none, because it looks safe.
    log "WARNING: could not preserve ${running_id:0:19}; no rollback target for this deploy"
    return 0
  fi

  # Drop the previous target only after the new one is confirmed, so a failure
  # here cannot leave nothing at all.
  local stale
  stale="$(priv docker images "${IMAGE%:*}" --format '{{.Tag}}' \
    | grep '^prev-' | grep -v '^prev$' || true)"

  if ! priv docker image inspect "${prev_tag}" >/dev/null 2>&1; then
    log "WARNING: tag ${prev_tag} did not stick; no rollback target for this deploy"
    return 0
  fi
  log "preserving the running image ${running_id:0:19} as ${prev_tag}"

  if [ -n "${stale}" ]; then
    while read -r old; do
      [ -n "${old}" ] && priv docker rmi "${IMAGE%:*}:${old}" >/dev/null 2>&1 || true
    done <<< "${stale}"
  fi
  return 0
}

build_image() {
  log "building ${IMAGE} for linux/${TARGET_ARCH}"

  # --platform is not optional: see defect 1. buildx --load keeps the result in
  # the docker daemon so compose can see it.
  DOCKER_BUILDKIT=1 docker buildx build \
    --platform "linux/${TARGET_ARCH}" \
    --tag "${IMAGE}" \
    --load \
    "$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

  # Refuse to deploy an image that is not the host arch. This is the gate that
  # would have caught the 615-failure arm64 incident.
  local got
  got="$(docker image inspect "${IMAGE}" --format '{{.Architecture}}')"
  [ "${got}" = "${TARGET_ARCH}" ] || \
    die "built image is ${got}, expected ${TARGET_ARCH} — refusing to deploy"
  log "image architecture verified: ${got}"
}

# --- deploy ------------------------------------------------------------------
deploy_container() {
  log "writing ${OPT_DIR}/docker-compose.yml"
  priv mkdir -p "${OPT_DIR}"
  priv cp "$(dirname "${BASH_SOURCE[0]}")/../../docker-compose.yml" \
          "${OPT_DIR}/docker-compose.yml"
  priv chown "$(id -un):$(id -gn)" "${OPT_DIR}/docker-compose.yml"

  log "starting ${CONTAINER}"
  # --force-recreate is not optional. The compose file names the image
  # mona-mcp:latest, and a build replaces what that tag points at without
  # changing the name. Compose therefore sees no change in the desired state and
  # reuses the existing container: the build finishes, the deploy reports
  # success, and the OLD image is still serving. Observed on the host — latest
  # was e54802a7c458 while the container ran f67bfe95db40, three deploys later.
  # A rollback tag built on that assumption is also wrong, because it records an
  # image that was never the one serving.
  priv docker compose -f "${OPT_DIR}/docker-compose.yml" up -d \
    --remove-orphans --force-recreate

  log "waiting for /livez on 127.0.0.1:${HOST_PORT}"
  local i st
  # /livez, not /healthz: this is a startup wait, so it must not be held hostage
  # to the upstream. /healthz answers 503 (or nothing, within 3s) when MoNA is
  # slow, which would make a good deploy look like a failed one.
  for i in $(seq 1 30); do
    if curl -fsS "http://127.0.0.1:${HOST_PORT}/livez" >/dev/null 2>&1; then
      log "server is answering after ${i}s"
      break
    fi
    sleep 1
  done
  if [ "${i}" -ge 30 ]; then
    # Do not leave a broken container running: show why, then bail.
    log "server never came up; container state:"
    priv docker ps -a --filter "name=${CONTAINER}" \
      --format '{{.Names}} {{.Status}} {{.Ports}}' || true
    priv docker logs --tail 30 "${CONTAINER}" 2>&1 || true
    die "container did not start"
  fi

  # The health gate must pass, not merely start: `unhealthy` for 615 probes is
  # what an un-gated deploy looks like. This block used to be unreachable — the
  # loop above returned first — so the gate that would have caught the 615-probe
  # incident never ran.
  log "waiting for the Docker HEALTHCHECK to report healthy"
  st=unknown
  for i in $(seq 1 12); do
    st="$(priv docker inspect "${CONTAINER}" --format '{{.State.Health.Status}}' 2>/dev/null || echo unknown)"
    case "${st}" in
      healthy)   log "healthcheck: healthy"; return 0 ;;
      unhealthy) priv docker logs --tail 30 "${CONTAINER}" 2>&1 || true; die "healthcheck reports unhealthy" ;;
    esac
    sleep 5
  done
  log "healthcheck still ${st} after 60s; failing the deploy rather than"
  log "reporting success for a container that never became healthy"
  priv docker ps --filter "name=${CONTAINER}" \
    --format '{{.Names}} {{.Status}} {{.Ports}}' || true
  die "healthcheck never reported healthy (last status: ${st})"
}

# --- nginx -------------------------------------------------------------------
deploy_nginx() {
  log "installing ${NGINX_DST}"
  priv cp "${NGINX_SRC}" "${NGINX_DST}"
  log "nginx -t"
  priv nginx -t
  log "reloading nginx"
  priv systemctl reload nginx
}

# --- certificate renewal (defect 3) ------------------------------------------
# Moves the lineage off authenticator=manual (root, never swept) onto
# authenticator=webroot as the certbot user, which is what every other lineage
# here uses. The ACME challenge location in the vhost must exist first, so this
# runs AFTER deploy_nginx.
renew_cert() {
  log "installing the ACME challenge location (required for webroot renewal)"
  # deploy_nginx already installed it; nothing to do but confirm.
  priv grep -q 'acme-challenge' "${NGINX_DST}" || \
    die "${NGINX_DST} has no acme-challenge location — webroot renewal cannot work"

  log "handing /etc/letsencrypt back to the certbot user"
  # The whole tree, not just mona: the role's own converge task does the same
  # find-and-chown, and a root-owned lineage is invisible to the sweep.
  priv find /etc/letsencrypt \
    \( ! -user certbot -o ! -group certbot \) \
    -exec chown -h certbot:certbot {} +

  local current_auth
  current_auth="$(priv grep -E '^authenticator' \
    "/etc/letsencrypt/renewal/${DOMAIN}.conf" 2>/dev/null | head -1 || true)"
  log "current authenticator: ${current_auth:-<none>}"

  if [ "${current_auth}" = "authenticator = webroot" ]; then
    log "lineage is already webroot — nothing to do"
    return 0
  fi

  log "reconfiguring the lineage to authenticator=webroot (as the certbot user)"
  # reconfigure keeps the existing cert/key and rewrites the renewal conf.
  priv runuser -u certbot -- /usr/local/sbin/certbot-apptainer reconfigure \
    --cert-name "${DOMAIN}" \
    --authenticator webroot \
    --webroot-path /var/lib/letsencrypt \
    --non-interactive

  log "verifying the renewal path end to end (dry run, staging server)"
  # A dry run is the only honest proof: the timer rates itself as succeeding
  # even when a lineage's authenticator cannot work (see cert-expiry-alerts.yml).
  priv runuser -u certbot -- /usr/local/sbin/certbot-apptainer renew \
    --dry-run --noninteractive --no-random-sleep-on-renew \
    --cert-name "${DOMAIN}" 2>&1 | tail -20 || \
    die "certbot dry-run failed for ${DOMAIN} — renewal is NOT proven"
  log "dry-run renewal succeeded"
}

# --- verify ------------------------------------------------------------------
verify() {
  log "container state"
  priv docker ps --filter "name=${CONTAINER}" \
    --format '{{.Names}} {{.Status}} {{.Ports}}'

  log "loopback healthz"
  curl -fsS "http://127.0.0.1:${HOST_PORT}/healthz"; echo

  log "public healthz via ${PUBLIC_URL}"
  curl -fsS "${PUBLIC_URL}/healthz"; echo

  log "public MCP tools/list"
  curl -fsS -X POST "${PUBLIC_URL}/mcp" \
    -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | head -c 400; echo

  log "listening sockets (must be 127.0.0.1, never 0.0.0.0)"
  sudo ss -tlnp 2>/dev/null | grep ":${HOST_PORT}" || echo "  (no listener on ${HOST_PORT})"
}

# --- rollback ----------------------------------------------------------------
rollback() {
  log "restoring the previous image"
  # save_rollback_target retags the serving image as mona-mcp:prev on every
  # deploy, so exactly one such tag exists and there is no ordering to guess.
  local prev
  prev="$(priv docker images "${IMAGE%:*}" --format '{{.Tag}}' | grep -x 'prev' || true)"
  [ -n "${prev}" ] || die "no previous mona-mcp image to roll back to"
  log "current latest is $(priv docker image inspect "${IMAGE}" --format '{{.Id}}' 2>/dev/null || echo absent)"
  log "restoring mona-mcp:${prev}"
  priv docker tag "mona-mcp:${prev}" "${IMAGE}"
  priv docker compose -f "${OPT_DIR}/docker-compose.yml" up -d --force-recreate
  verify
}

# --- main --------------------------------------------------------------------
main() {
  local mode=deploy
  case "${1:-}" in
    --build)    mode=build ;;
    --verify)   mode=verify ;;
    --rollback) mode=rollback ;;
    ""|--deploy) mode=deploy ;;
    *) die "unknown argument: $1 (use --build, --verify, --rollback)" ;;
  esac

  preflight

  case "${mode}" in
    build)
      build_image
      ;;
    verify)
      verify
      ;;
    rollback)
      rollback
      ;;
    deploy)
      # Preserve what is serving BEFORE the build moves latest. After the build
      # the container is still on the old image, but latest already names the
      # new one, so the distinction has to be captured now.
      save_rollback_target
      build_image
      # nginx before the cert step: the ACME challenge location must exist
      # before webroot renewal can be proven.
      deploy_nginx
      deploy_container
      renew_cert
      verify
      ;;
  esac

  log "done (${mode})"
}

main "$@"