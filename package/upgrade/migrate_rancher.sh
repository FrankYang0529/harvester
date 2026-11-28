# Steps that move a cluster off the embedded Rancher of v1.9.x, the last release that has one.
# upgrade_manifests.sh runs them in the apply-manifests Job, before the node phase. Each step reads
# the cluster and changes only what differs from its goal, so the Job can rerun after a crash at
# any point. On a cluster without the embedded Rancher every step does nothing.

MIGRATION_NAMESPACE=harvester-system
# Records that the preflight passed for an upgrade, with the baseline it took.
MIGRATION_CONFIGMAP=harvester-rancher-migration
MIGRATION_SNAPSHOT_PLAN=harvester-etcd-snapshot
MIGRATION_POLL_SECONDS=${MIGRATION_POLL_SECONDS:-5}
ETCDCTL_TLS_DIR=/var/lib/rancher/rke2/server/tls/etcd

migration_log() {
  echo "[rancher-migration] $*"
}

migration_fail() {
  echo "[rancher-migration] ERROR: $*" >&2
  exit 1
}

# kube_read runs kubectl and prints its output. A resource type that the cluster does not have
# prints nothing, which is how every Rancher type looks once Rancher is gone.
kube_read() {
  local err out rc=0
  err=$(mktemp)
  out=$(kubectl "$@" 2>"$err") || rc=$?
  if [ "$rc" -ne 0 ] && ! grep -q "the server doesn't have a resource type" "$err"; then
    cat "$err" >&2
    rm -f "$err"
    return "$rc"
  fi
  rm -f "$err"
  [ "$rc" -eq 0 ] && printf '%s' "$out"
  return 0
}

# kube_get RESOURCE NAMESPACE NAME prints the object as JSON, or nothing when it does not exist.
kube_get() {
  kube_read get "$1" "$3" ${2:+-n "$2"} -o json --ignore-not-found
}

# kube_list RESOURCE [NAMESPACE] prints the objects as a JSON array, from every namespace when
# NAMESPACE is empty.
kube_list() {
  local out
  if [ -n "$2" ]; then
    out=$(kube_read get "$1" -n "$2" -o json) || return 1
  else
    out=$(kube_read get "$1" -A -o json) || return 1
  fi
  if [ -z "$out" ]; then
    echo '[]'
  else
    jq -c '.items' <<<"$out"
  fi
}

# kube_put RESOURCE FILE creates the object in FILE, or replaces the whole object when it exists.
kube_put() {
  local namespace name existing
  namespace=$(jq -r '.metadata.namespace // ""' "$2")
  name=$(jq -r '.metadata.name' "$2")
  existing=$(kube_get "$1" "$namespace" "$name") || return 1
  if [ -n "$existing" ]; then
    kubectl replace -f "$2"
  else
    kubectl create -f "$2"
  fi
}

# The embedded Rancher is there until the migration uninstalls its release, even at 0 replicas.
# Every step checks this first, so a cluster that never had it, or no longer has it, skips them.
embedded_rancher_present() {
  local rancher
  rancher=$(kube_get deployments cattle-system rancher) || exit 1
  [ -n "$rancher" ]
}

# The image of the harvester chart's own Jobs. Every node has it.
general_job_image() {
  local values
  values=$(helm get values harvester -n harvester-system -a -o json) || return 1
  jq -er '.generalJob.image | select(.repository and .tag) | "\(.repository):\(.tag)"' <<<"$values"
}

# run_node_plan NAME SELECTOR CONCURRENCY TIMEOUT SCRIPT applies the SUC Plan cattle-system/NAME,
# which runs SCRIPT with sh -e on the host of every node whose labels match SELECTOR, a JSON
# object. It waits up to TIMEOUT seconds until each of those nodes ran this version of the Plan.
# SUC labels a node once it ran a version, so applying the same Plan again runs nothing.
run_node_plan() {
  local name=$1 selector=$2 concurrency=$3 timeout=$4 script=$5
  local image version manifest plan nodes pending waited=0
  image=$(general_job_image) || migration_fail "cannot read the generalJob image of the harvester chart"
  version=$(printf '%s\n%s\n%s\n' "$image" "$selector" "$script" | sha256sum | cut -c1-32)
  manifest=$(mktemp --suffix=.json)
  jq -n --arg name "$name" --argjson selector "$selector" --argjson concurrency "$concurrency" \
    --arg image "$image" --arg version "$version" --arg script "$script" '{
      apiVersion: "upgrade.cattle.io/v1",
      kind: "Plan",
      metadata: {name: $name, namespace: "cattle-system"},
      spec: {
        concurrency: $concurrency,
        nodeSelector: {matchLabels: $selector},
        serviceAccountName: "system-upgrade-controller",
        tolerations: [{operator: "Exists"}],
        version: $version,
        upgrade: {image: $image, command: ["chroot", "/host", "sh", "-ec"], args: [$script]}
      }
    }' >"$manifest"
  kube_put plans.upgrade.cattle.io "$manifest" || exit 1
  rm -f "$manifest"

  while :; do
    plan=$(kube_get plans.upgrade.cattle.io cattle-system "$name") || exit 1
    nodes=$(kube_list nodes) || exit 1
    pending=$(jq -r --argjson plan "${plan:-null}" --argjson selector "$selector" --arg version "$version" \
      --arg label "plan.upgrade.cattle.io/$name" '
      ($plan.status.latestHash // "") as $hash
      | [.[] | .metadata.labels as $labels
        | select($selector | to_entries | all($labels[.key] == .value))
        | select($plan.status.latestVersion != $version or $hash == "" or $labels[$label] != $hash)
        | .metadata.name]
      | join(" ")' <<<"$nodes")
    if [ -z "$pending" ]; then
      migration_log "Plan $name ran on every selected node"
      return 0
    fi
    if [ "$waited" -ge "$timeout" ]; then
      migration_fail "Plan cattle-system/$name did not finish in ${timeout}s on: $pending"
    fi
    migration_log "waiting for Plan $name on: $pending"
    sleep "$MIGRATION_POLL_SECONDS"
    waited=$((waited + MIGRATION_POLL_SECONDS))
  done
}

# migration_problems prints one line for each reason the cluster is not quiet enough to remove
# Rancher. A Rancher type the cluster lacks has nothing to check.
migration_problems() {
  local secrets nodes pods controlplanes machines
  secrets=$(kube_list secrets fleet-local) || exit 1
  nodes=$(kube_list nodes) || exit 1
  pods=$(kube_list pods cattle-system) || exit 1
  controlplanes=$(kube_list rkecontrolplanes.rke.cattle.io fleet-local) || exit 1
  machines=$(kube_list machines.cluster.x-k8s.io fleet-local) || exit 1

  # Rancher's own reading of a plan Secret: plan-state is succeeded, or an agent that writes no
  # plan-state has applied the current plan. Any other plan would run again on the node.
  jq -r '.[] | select(.type == "rke.cattle.io/machine-plan" and (.data.plan // "") != "")
    | (.data["plan-state"] // "" | @base64d) as $state
    | select($state != "succeeded" and ($state != "" or .data.plan != .data.appliedPlan))
    | "plan Secret fleet-local/\(.metadata.name) has not applied its plan (plan-state \"\($state)\")"' <<<"$secrets"
  jq -r '.[] | select(.type == "rke.cattle.io/machine-plan") | (.metadata.annotations // {}) as $a
    | select((($a["rke.cattle.io/pre-drain"] // "") != "" and $a["rke.cattle.io/pre-drain"] != ($a["harvesterhci.io/pre-hook"] // ""))
      or (($a["rke.cattle.io/post-drain"] // "") != "" and $a["rke.cattle.io/post-drain"] != ($a["harvesterhci.io/post-hook"] // "")))
    | "plan Secret fleet-local/\(.metadata.name) has a drain hook that nothing acknowledged"' <<<"$secrets"
  jq -r '.[] | (.metadata.annotations // {}) as $a
    | (select($a | has("etcd.rke2.cattle.io/remove")) | "node \(.metadata.name) has a pending etcd member removal"),
      (select($a["harvesterhci.io/promote-status"] == "running") | "node \(.metadata.name) is being promoted")' <<<"$nodes"
  jq -r '.[] | select((.metadata.name | startswith("helm-operation-")) and (.status.phase == "Pending" or .status.phase == "Running"))
    | "Rancher runs the helm operation cattle-system/\(.metadata.name)"' <<<"$pods"
  jq -r '.[]
    | (select((.spec.rotateCertificates.generation // 0) > (.status.certificateRotationGeneration // 0))
      | "RKEControlPlane fleet-local/\(.metadata.name) is rotating certificates"),
      (select((.spec.rotateEncryptionKeys.generation // 0) > (.status.rotateEncryptionKeys.generation // 0))
      | "RKEControlPlane fleet-local/\(.metadata.name) is rotating encryption keys")' <<<"$controlplanes"
  jq -r '.[] | select(.status.phase != "Running")
    | "Machine fleet-local/\(.metadata.name) is \(.status.phase // "in no phase"), not Running"' <<<"$machines"
}

# etcd member IDs, from etcdctl in a running etcd pod. They are only for the later comparison, so a
# failure here is a warning.
etcd_member_lines() {
  local pods pod members
  pods=$(kube_list pods kube-system) || exit 1
  pod=$(jq -r '[.[] | select(.metadata.labels.component == "etcd" and .status.phase == "Running") | .metadata.name] | sort | .[0] // empty' <<<"$pods")
  if [ -z "$pod" ] || ! members=$(kubectl exec -n kube-system "$pod" -- etcdctl --endpoints=https://127.0.0.1:2379 \
    --cacert="$ETCDCTL_TLS_DIR/server-ca.crt" --cert="$ETCDCTL_TLS_DIR/server-client.crt" \
    --key="$ETCDCTL_TLS_DIR/server-client.key" member list </dev/null); then
    migration_log "WARNING: cannot list the etcd members; the baseline has none" >&2
    return 0
  fi
  # etcdctl's simple output: ID, STATUS, NAME, PEER ADDRS, CLIENT ADDRS, IS LEARNER.
  jq -rR 'split(", ") | select(length >= 3)
    | "etcd/\(if .[2] == "" then "unstarted-" + .[0] else .[2] end)/id\t\(.[0])"' <<<"$members"
}

# The baseline that the final check compares with: node UIDs, etcd member IDs and VMI UIDs, as
# sorted "key<TAB>value" lines with the keys of hack/rancher-free/snapshot.sh.
migration_baseline() {
  local nodes vmis members
  nodes=$(kube_list nodes) || exit 1
  vmis=$(kube_list virtualmachineinstances.kubevirt.io) || exit 1
  members=$(etcd_member_lines) || exit 1
  {
    jq -r '.[] | "node/\(.metadata.name)/uid\t\(.metadata.uid)"' <<<"$nodes"
    [ -z "$members" ] || echo "$members"
    jq -r '.[] | "vmi/\(.metadata.namespace)/\(.metadata.name)/uid\t\(.metadata.uid)"' <<<"$vmis"
  } | LC_ALL=C sort
}

# The etcd snapshot runs on the first control-plane node, by name.
migration_snapshot_node() {
  local nodes
  nodes=$(kube_list nodes) || exit 1
  jq -r '[.[] | select(.metadata.labels["node-role.kubernetes.io/control-plane"] == "true") | .metadata.name] | sort | .[0] // empty' <<<"$nodes"
}

# Before the migration changes anything, check that the cluster is quiet, record a baseline,
# and take an etcd snapshot. A failed check aborts the upgrade with the reasons. The record makes
# a rerun of the same upgrade skip the checks, which the migration's own changes would fail.
migrate_rancher_preflight() {
  local record problems agent external=false node snapshot baseline manifest
  if ! embedded_rancher_present; then
    migration_log "no embedded Rancher, nothing to migrate"
    return 0
  fi

  record=$(kube_get configmaps "$MIGRATION_NAMESPACE" "$MIGRATION_CONFIGMAP") || exit 1
  if [ -n "$record" ] && [ "$(jq -r '.data.upgrade // ""' <<<"$record")" = "$HARVESTER_UPGRADE_NAME" ]; then
    migration_log "the preflight passed earlier in upgrade $HARVESTER_UPGRADE_NAME"
    snapshot=$(jq -r '.data.etcdSnapshot' <<<"$record")
    node=$(jq -r '.data.etcdSnapshotNode' <<<"$record")
  else
    problems=$(migration_problems) || exit 1
    if [ -n "$problems" ]; then
      while IFS= read -r line; do
        echo "[rancher-migration] preflight: $line" >&2
      done <<<"$problems"
      migration_fail "the cluster is not ready to move off the embedded Rancher; nothing was changed"
    fi

    # An external Rancher that imported this cluster runs cattle-cluster-agent. Later steps keep
    # what that Rancher needs.
    agent=$(kube_get deployments cattle-system cattle-cluster-agent) || exit 1
    [ -n "$agent" ] && external=true

    node=$(migration_snapshot_node) || exit 1
    [ -n "$node" ] || migration_fail "no control-plane node to take the etcd snapshot on"
    snapshot="pre-upgrade-$HARVESTER_UPGRADE_NAME"
    baseline=$(migration_baseline) || exit 1

    manifest=$(mktemp --suffix=.json)
    jq -n --arg namespace "$MIGRATION_NAMESPACE" --arg name "$MIGRATION_CONFIGMAP" \
      --arg upgrade "$HARVESTER_UPGRADE_NAME" --arg external "$external" \
      --arg baseline "$baseline" --arg snapshot "$snapshot" --arg node "$node" '{
        apiVersion: "v1",
        kind: "ConfigMap",
        metadata: {name: $name, namespace: $namespace},
        data: {upgrade: $upgrade, externalRancher: $external, baseline: $baseline,
          etcdSnapshot: $snapshot, etcdSnapshotNode: $node}
      }' >"$manifest"
    kube_put configmaps "$manifest" || exit 1
    rm -f "$manifest"
    migration_log "preflight passed, baseline recorded in $MIGRATION_NAMESPACE/$MIGRATION_CONFIGMAP (external Rancher: $external)"
  fi

  run_node_plan "$MIGRATION_SNAPSHOT_PLAN" "$(jq -cn --arg node "$node" '{"kubernetes.io/hostname": $node}')" 1 600 "
rke2=/opt/rke2/bin/rke2
[ -x \"\$rke2\" ] || rke2=\$(command -v rke2)
\"\$rke2\" etcd-snapshot save --name $snapshot"
  kubectl delete plans.upgrade.cattle.io "$MIGRATION_SNAPSHOT_PLAN" -n cattle-system --ignore-not-found
  migration_log "etcd snapshot $snapshot taken on $node"
}
