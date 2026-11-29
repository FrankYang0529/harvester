#!/bin/sh
# Writes one RKE2 node file from the Secret of a settings Plan, and restarts RKE2 only when the
# file changed. The system-upgrade-controller runs it on one node at a time, as the Plan
# sync-rke2-registries ("registries" mode) or sync-rke2-proxy ("proxy" mode):
#
#   registries  /etc/rancher/rke2/registries.yaml.
#   proxy       HTTP_PROXY, HTTPS_PROXY and NO_PROXY in /etc/default/rke2-server and
#               /etc/default/rke2-agent. The RKE2 units read /etc/default/%N, so the values
#               survive install.sh rewriting the units. Other lines in those files stay.
#
# The Plan sets CONFIG_DIR, where its Secret is mounted, and RESTART_LEASE_NAMESPACE,
# RESTART_LEASE_NAME and RESTART_LEASE_HOLDER. Before it changes a file, the script waits until
# Harvester has given the RKE2 restart lease to this Plan, so that no other node restarts RKE2
# at the same time.
set -e

MODE=$1
HOST_DIR=${HOST_DIR:-/host}
NODE=$SYSTEM_UPGRADE_NODE_NAME
WAIT_SECONDS=${WAIT_SECONDS:-600}
POLL_SECONDS=${POLL_SECONDS:-10}
KUBECTL="$HOST_DIR/$(readlink "$HOST_DIR/var/lib/rancher/rke2/bin")/kubectl"
YQ="$HOST_DIR/usr/bin/yq"
REGISTRIES="$HOST_DIR/etc/rancher/rke2/registries.yaml"
PROXY_KEYS='^(HTTP_PROXY|HTTPS_PROXY|NO_PROXY)='
# The marker survives a crash between writing a file and the end of the restart, so that the
# next run restarts RKE2 even though the file is up to date.
PENDING="$HOST_DIR/var/lib/rancher/rke2/harvester-$SYSTEM_UPGRADE_PLAN_NAME.restart-pending"
export LC_ALL=C

case "$MODE" in
  registries) SOURCE="$CONFIG_DIR/registries.yaml" ;;
  proxy) SOURCE="$CONFIG_DIR/proxy.env" ;;
  *)
    echo "Mode $MODE is not supported."
    exit 1
    ;;
esac
if [ ! -f "$SOURCE" ]; then
  echo "$SOURCE is missing."
  exit 1
fi
# Kubernetes updates a mounted Secret in place, so work on a copy.
DESIRED=$(mktemp)
trap 'rm -f "$DESIRED"' EXIT
cp "$SOURCE" "$DESIRED"

host_systemctl() {
  chroot "$HOST_DIR" systemctl "$@"
}

# Replaces file $1 with stdin. The temp file sits in the same directory, so the rename is atomic.
replace_file() {
  mkdir -p "$(dirname "$1")"
  (umask 077 && cat > "$1.harvester-tmp")
  mv -f "$1.harvester-tmp" "$1"
}

# Prints file $1 as JSON with sorted keys, or nothing when the file is missing or empty. RKE2
# parses the file as YAML, so a YAML file and the JSON that CAPR wrote compare equal. Without
# yq on the host it prints the bytes: Harvester renders the same bytes as CAPR did.
canonical_registries() {
  if [ ! -s "$1" ]; then
    return 0
  fi
  if [ -x "$YQ" ]; then
    "$YQ" -o=json -I=0 'sort_keys(..)' "$1"
  else
    cat "$1"
  fi
}

proxy_lines() {
  if [ -f "$1" ]; then
    grep -E "$PROXY_KEYS" "$1" | sort
  fi
}

proxy_changed() {
  for unit in rke2-server rke2-agent; do
    if [ "$(proxy_lines "$HOST_DIR/etc/default/$unit")" != "$(proxy_lines "$DESIRED")" ]; then
      return 0
    fi
  done
  return 1
}

write_files() {
  case "$MODE" in
    registries)
      replace_file "$REGISTRIES" < "$DESIRED"
      ;;
    proxy)
      for unit in rke2-server rke2-agent; do
        file="$HOST_DIR/etc/default/$unit"
        {
          if [ -f "$file" ]; then grep -v -E "$PROXY_KEYS" "$file" || true; fi
          cat "$DESIRED"
        } | replace_file "$file"
      done
      ;;
  esac
}

lease_holder() {
  "$KUBECTL" get lease "$RESTART_LEASE_NAME" -n "$RESTART_LEASE_NAMESPACE" \
    -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true
}

wait_for_lease() {
  waited=0
  until [ "$(lease_holder)" = "$RESTART_LEASE_HOLDER" ]; do
    if [ "$waited" -ge "$WAIT_SECONDS" ]; then
      echo "The RKE2 restart lease is held by $(lease_holder), not $RESTART_LEASE_HOLDER. A retry continues later."
      exit 1
    fi
    sleep "$POLL_SECONDS"
    waited=$((waited + POLL_SECONDS))
  done
}

node_ready() {
  [ "$("$KUBECTL" get node "$NODE" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)" = True ]
}

restart_rke2() {
  if host_systemctl is-active --quiet rke2-server; then
    unit=rke2-server
  elif host_systemctl is-active --quiet rke2-agent; then
    unit=rke2-agent
  else
    echo "Neither rke2-server nor rke2-agent is running. RKE2 reads the new file when it starts."
    return 0
  fi
  echo "Restarting $unit"
  timeout "$WAIT_SECONDS" chroot "$HOST_DIR" systemctl restart "$unit"
  waited=0
  until node_ready; do
    if [ "$waited" -ge "$WAIT_SECONDS" ]; then
      echo "Node $NODE is not Ready after the restart of $unit."
      exit 1
    fi
    sleep "$POLL_SECONDS"
    waited=$((waited + POLL_SECONDS))
  done
}

CHANGED=false
case "$MODE" in
  registries)
    WANT=$(canonical_registries "$DESIRED")
    if ! HAVE=$(canonical_registries "$REGISTRIES" 2>&1); then
      HAVE="unparsable: $HAVE"
    fi
    if [ "$WANT" != "$HAVE" ]; then CHANGED=true; fi
    ;;
  proxy)
    if proxy_changed; then CHANGED=true; fi
    ;;
esac
if [ "$CHANGED" = false ] && [ ! -e "$PENDING" ]; then
  echo "The $MODE file is up to date."
  exit 0
fi

wait_for_lease
touch "$PENDING"
if [ "$CHANGED" = true ]; then
  echo "Writing the $MODE file"
  write_files
fi
restart_rke2
rm -f "$PENDING"
echo "Done"
