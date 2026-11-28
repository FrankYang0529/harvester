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

# sha256 of stdin.
digest_of() {
  sha256sum | cut -d' ' -f1
}

# admin_material reads an admin credential Secret and prints, as canonical JSON, what
# decides how admin logs in. Equal material means equal logins.
admin_material() {
  jq -cS '{hash: (.metadata.annotations["harvesterhci.io/password-hash"] // ""),
    username: (.data.username // "" | @base64d), password: (.data.password // ""),
    salt: (.data.salt // ""), mustChangePassword: (.data.mustChangePassword // "" | @base64d)}'
}

# rancher_admin_material prints the material of Rancher's admin User in the form of
# admin_material, or nothing when Rancher has no admin User. Rancher keeps the hash in
# cattle-local-user-passwords with the encodings that Harvester reads, so it copies unchanged. A User
# from before Rancher kept passwords in Secrets holds a bcrypt hash itself.
rancher_admin_material() {
  local users user secret
  users=$(kube_list users.management.cattle.io) || exit 1
  user=$(jq -c 'map(select(.metadata.labels["authz.management.cattle.io/bootstrapping"] == "admin-user"))
    + map(select(.username == "admin")) | .[0] // empty' <<<"$users")
  [ -n "$user" ] || return 0
  secret=$(kube_get secrets cattle-local-user-passwords "$(jq -r .metadata.name <<<"$user")") || exit 1
  if [ -n "$secret" ]; then
    jq -cS --argjson user "$user" '{hash: (.metadata.annotations["cattle.io/password-hash"] // ""), username: "admin",
      password: (.data.password // ""), salt: (.data.salt // ""),
      mustChangePassword: ($user.mustChangePassword // false | tostring)}' <<<"$secret"
  else
    jq -cS '{hash: "bcrypt", username: "admin", password: (.password // "" | @base64), salt: "",
      mustChangePassword: (.mustChangePassword // false | tostring)}' <<<"$user"
  fi
}

# copy_admin_credential writes harvester-admin from Rancher's admin password. It records the digest of
# what it wrote, so it overwrites only its own copy: once admin changed the password in Harvester,
# or rancherd reset-admin wrote it, the Secret is no longer the copy and stays as it is.
copy_admin_credential() {
  local desired digest secret current manifest
  desired=$(rancher_admin_material) || exit 1
  if [ -z "$desired" ]; then
    migration_log "Rancher has no admin User, so Harvester creates its default admin credential"
    return 0
  fi
  jq -e '.password != "" and (.hash == "bcrypt" or .hash == "pbkdf2sha3512" and .salt != "")' <<<"$desired" >/dev/null ||
    migration_fail "Rancher keeps the admin password in a form that Harvester cannot read"
  digest=$(digest_of <<<"$desired")

  secret=$(kube_get secrets "$MIGRATION_NAMESPACE" harvester-admin) || exit 1
  if [ -n "$secret" ]; then
    current=$(admin_material <<<"$secret" | digest_of)
    if [ "$current" = "$digest" ]; then
      migration_log "the admin credential is Rancher's"
      return 0
    fi
    if [ "$(jq -r '.metadata.annotations["harvesterhci.io/migrated-credential-digest"] // ""' <<<"$secret")" != "$current" ]; then
      migration_log "the admin credential changed after the migration copied it, so it stays"
      return 0
    fi
  fi

  manifest=$(mktemp --suffix=.json)
  jq -n --argjson m "$desired" --arg namespace "$MIGRATION_NAMESPACE" --arg digest "$digest" '{
    apiVersion: "v1",
    kind: "Secret",
    type: "Opaque",
    metadata: {name: "harvester-admin", namespace: $namespace, annotations: {
      "harvesterhci.io/password-hash": $m.hash, "harvesterhci.io/migrated-credential-digest": $digest}},
    data: ({username: ($m.username | @base64), password: $m.password, mustChangePassword: ($m.mustChangePassword | @base64)}
      + (if $m.salt == "" then {} else {salt: $m.salt} end))
  }' >"$manifest"
  kube_put secrets "$manifest" || exit 1
  rm -f "$manifest"
  secret=$(kube_get secrets "$MIGRATION_NAMESPACE" harvester-admin) || exit 1
  [ "$(admin_material <<<"$secret" | digest_of)" = "$digest" ] ||
    migration_fail "$MIGRATION_NAMESPACE/harvester-admin differs from Rancher's admin password"
  migration_log "copied Rancher's admin password to $MIGRATION_NAMESPACE/harvester-admin"
}

# copy_cluster_token writes harvester-cluster-token from the token that the cluster's servers share.
copy_cluster_token() {
  local state token secret manifest
  state=$(kube_get secrets fleet-local local-rke-state) || exit 1
  if [ -z "$state" ]; then
    migration_log "no fleet-local/local-rke-state, so there is no cluster token to copy"
    return 0
  fi
  token=$(jq -r '.data.serverToken // ""' <<<"$state")
  [ -n "$token" ] || migration_fail "fleet-local/local-rke-state has no serverToken"

  secret=$(kube_get secrets "$MIGRATION_NAMESPACE" harvester-cluster-token) || exit 1
  if [ -n "$secret" ] && [ "$(jq -r '.data.token // ""' <<<"$secret")" = "$token" ]; then
    migration_log "the cluster token is copied"
    return 0
  fi
  manifest=$(mktemp --suffix=.json)
  jq -n --arg namespace "$MIGRATION_NAMESPACE" --arg token "$token" '{
    apiVersion: "v1", kind: "Secret", type: "Opaque",
    metadata: {name: "harvester-cluster-token", namespace: $namespace},
    data: {token: $token}
  }' >"$manifest"
  kube_put secrets "$manifest" || exit 1
  rm -f "$manifest"
  secret=$(kube_get secrets "$MIGRATION_NAMESPACE" harvester-cluster-token) || exit 1
  [ "$(jq -r '.data.token // ""' <<<"$secret" | digest_of)" = "$(digest_of <<<"$token")" ] ||
    migration_fail "$MIGRATION_NAMESPACE/harvester-cluster-token differs from the serverToken"
  migration_log "copied the cluster token to $MIGRATION_NAMESPACE/harvester-cluster-token"
}

# copy_ingress_ca gives Harvester's ingress certificate the CA of Rancher's, which clients may
# have pinned. Harvester signs its certificate with whatever CA this Secret holds.
copy_ingress_ca() {
  local source desired target manifest
  source=$(kube_get secrets cattle-system tls-rancher-internal-ca) || exit 1
  if [ -z "$source" ]; then
    migration_log "no cattle-system/tls-rancher-internal-ca, so Harvester creates its own CA"
    return 0
  fi
  desired=$(jq -cS '{"tls.crt": .data["tls.crt"], "tls.key": .data["tls.key"]}' <<<"$source")
  jq -e '.["tls.crt"] and .["tls.key"]' <<<"$desired" >/dev/null ||
    migration_fail "cattle-system/tls-rancher-internal-ca has no tls.crt or tls.key"

  target=$(kube_get secrets cattle-system tls-harvester-ingress-ca) || exit 1
  if [ -n "$target" ] && [ "$(jq -cS '{"tls.crt": .data["tls.crt"], "tls.key": .data["tls.key"]}' <<<"$target")" = "$desired" ]; then
    migration_log "the ingress CA is Rancher's"
    return 0
  fi
  manifest=$(mktemp --suffix=.json)
  jq -n --argjson data "$desired" '{
    apiVersion: "v1", kind: "Secret", type: "kubernetes.io/tls",
    metadata: {name: "tls-harvester-ingress-ca", namespace: "cattle-system"},
    data: $data
  }' >"$manifest"
  kube_put secrets "$manifest" || exit 1
  rm -f "$manifest"
  target=$(kube_get secrets cattle-system tls-harvester-ingress-ca) || exit 1
  [ "$(jq -cS '{"tls.crt": .data["tls.crt"], "tls.key": .data["tls.key"]}' <<<"$target" | digest_of)" = "$(digest_of <<<"$desired")" ] ||
    migration_fail "cattle-system/tls-harvester-ingress-ca differs from cattle-system/tls-rancher-internal-ca"
  migration_log "copied Rancher's CA to cattle-system/tls-harvester-ingress-ca"
}

# The UI treats the local cluster as Harvester only when Rancher's management Cluster says so.
ensure_local_cluster_provider() {
  local cluster
  cluster=$(kube_get clusters.management.cattle.io "" local) || exit 1
  if [ -z "$cluster" ] ||
    jq -e '.metadata.labels["provider.cattle.io"] == "harvester" or .status.provider == "harvester"' <<<"$cluster" >/dev/null; then
    return 0
  fi
  kubectl patch clusters.management.cattle.io local --type merge -p '{"metadata":{"labels":{"provider.cattle.io":"harvester"}}}'
  migration_log "labeled the management Cluster local with provider.cattle.io=harvester"
}

# Copy what lives only in Rancher's objects, before this release's Harvester starts.
# Registry Secrets and additional-ca stay in cattle-system and fleet-local, which remain.
migrate_rancher_copy_data() {
  embedded_rancher_present || return 0
  copy_admin_credential
  copy_cluster_token
  copy_ingress_ca
  ensure_local_cluster_provider
}

# With these annotations neither CAPI nor CAPR acts on a Machine, and deleting one would neither
# drain nor delete its node.
MACHINE_FREEZE_ANNOTATIONS='{"cluster.x-k8s.io/paused":"true","pre-drain.delete.hook.machine.cluster.x-k8s.io/harvester-teardown":"harvester","pre-terminate.delete.hook.machine.cluster.x-k8s.io/harvester-teardown":"harvester"}'

# Freeze CAPI and CAPR before the harvester chart moves to this release, so that no CAPR plan
# reaches a node afterwards. fleet keeps running.
migrate_rancher_freeze_capi() {
  local cluster machines name state controlplane waited=0
  embedded_rancher_present || return 0
  # migrate_rancher_remove_capi records this before it stops CAPI, whose objects a rerun can then no longer read.
  if [ -n "$(record_get capiRemovalBaseline)" ]; then
    migration_log "CAPI is being removed, so there is nothing left to freeze"
    return 0
  fi

  cluster=$(kube_get clusters.cluster.x-k8s.io fleet-local local) || exit 1
  if [ -n "$cluster" ] && [ "$(jq -r '.spec.paused' <<<"$cluster")" != true ]; then
    kubectl patch clusters.cluster.x-k8s.io local -n fleet-local --type merge -p '{"spec":{"paused":true}}'
  fi
  machines=$(kube_list machines.cluster.x-k8s.io fleet-local) || exit 1
  for name in $(jq -r --argjson want "$MACHINE_FREEZE_ANNOTATIONS" \
    '.[] | select((.metadata.annotations // {}) as $a | $want | keys | all(. as $k | $a | has($k)) | not) | .metadata.name' <<<"$machines"); do
    kubectl patch machines.cluster.x-k8s.io "$name" -n fleet-local --type merge \
      -p "{\"metadata\":{\"annotations\":$MACHINE_FREEZE_ANNOTATIONS}}"
  done
  # Its owner is the RKEControlPlane, which the migration deletes later. Rancher sets the owner only
  # when it creates the Secret.
  state=$(kube_get secrets fleet-local local-rke-state) || exit 1
  if [ -n "$state" ] && [ "$(jq '.metadata.ownerReferences // [] | length' <<<"$state")" != 0 ]; then
    kubectl patch secrets local-rke-state -n fleet-local --type merge -p '{"metadata":{"ownerReferences":null}}'
  fi

  cluster=$(kube_get clusters.cluster.x-k8s.io fleet-local local) || exit 1
  [ -z "$cluster" ] || [ "$(jq -r '.spec.paused' <<<"$cluster")" = true ] ||
    migration_fail "CAPI Cluster fleet-local/local is not paused"
  machines=$(kube_list machines.cluster.x-k8s.io fleet-local) || exit 1
  name=$(jq -r --argjson want "$MACHINE_FREEZE_ANNOTATIONS" \
    '[.[] | select((.metadata.annotations // {}) as $a | $want | keys | all(. as $k | $a | has($k)) | not) | .metadata.name] | join(" ")' <<<"$machines")
  [ -z "$name" ] || migration_fail "Machines without the freeze annotations: $name"
  state=$(kube_get secrets fleet-local local-rke-state) || exit 1
  [ -z "$state" ] || [ "$(jq '.metadata.ownerReferences // [] | length' <<<"$state")" = 0 ] ||
    migration_fail "fleet-local/local-rke-state still has an owner"

  # CAPR's planner reports that it stopped. A busy Rancher may take a while, which is no reason
  # to stop the upgrade: the pause holds either way.
  while [ -n "$cluster" ]; do
    controlplane=$(kube_get rkecontrolplanes.rke.cattle.io fleet-local local) || exit 1
    if [ -z "$controlplane" ] || jq -e '.status.conditions // [] | any(.type == "Ready" and (.message // "" | contains("paused")))' <<<"$controlplane" >/dev/null; then
      break
    fi
    if [ "$waited" -ge 60 ]; then
      migration_log "WARNING: RKEControlPlane fleet-local/local does not report the pause yet"
      break
    fi
    sleep "$MIGRATION_POLL_SECONDS"
    waited=$((waited + MIGRATION_POLL_SECONDS))
  done
  migration_log "CAPI and CAPR are frozen"
}

# The TLSStore default that Harvester's setting controller applies: Harvester's own certificate,
# unless the user set one in ssl-certificates.
ingress_tls_secret() {
  local setting
  setting=$(kube_get settings.harvesterhci.io "" ssl-certificates) || exit 1
  jq -r '(if (.value // "") != "" then .value else (.default // "") end) as $v
    | if $v == "" then "tls-harvester-ingress"
      else ($v | fromjson) as $c
        | if (($c.ca // "") + ($c.publicCertificate // "") + ($c.privateKey // "")) == "" then "tls-harvester-ingress" else "tls-ingress" end
      end' <<<"${setting:-null}"
}

# wait_for TIMEOUT DESCRIPTION COMMAND... retries COMMAND until it succeeds, for up to TIMEOUT seconds.
wait_for() {
  local timeout=$1 description=$2 waited=0
  shift 2
  until "$@"; do
    [ "$waited" -lt "$timeout" ] || migration_fail "gave up after ${timeout}s waiting for $description"
    migration_log "waiting for $description"
    sleep "$MIGRATION_POLL_SECONDS"
    waited=$((waited + MIGRATION_POLL_SECONDS))
  done
}

harvester_ingress_exists() {
  local ingress
  ingress=$(kube_get ingresses harvester-system harvester) || exit 1
  [ -n "$ingress" ]
}

tls_store_serves() {
  local store
  store=$(kube_get tlsstores.traefik.io cattle-system default) || exit 1
  [ "$(jq -r '.spec.defaultCertificate.secretName // ""' <<<"${store:-null}")" = "$1" ]
}

# harvester_serves_ui CURL-TLS-ARGS... checks the VIP as a browser would: the dashboard loads and
# an anonymous API call gets 401, over TLS that the arguments verify.
harvester_serves_ui() {
  local dashboard api
  dashboard=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "$@" "https://$HARVESTER_VIP/dashboard/" || true)
  api=$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "$@" "https://$HARVESTER_VIP/v1/harvester/harvesterhci.io.settings" || true)
  migration_log "https://$HARVESTER_VIP answers $dashboard for /dashboard/ and $api for an anonymous API call"
  [ "$dashboard" = 200 ] && [ "$api" = 401 ]
}

# Move the UI from Rancher to Harvester in one step. The harvester chart's Ingress comes up
# before rancher-expose goes, so traefik never lacks a route for the UI. Then traefik serves
# Harvester's certificate, which the copied CA signs.
migrate_rancher_cut_over_ui() {
  local chart pre_generation patch secret ca ca_file="" tls=(-k)
  embedded_rancher_present || return 0

  # admin may have changed the password in Rancher's UI while the upgrade ran.
  copy_admin_credential

  chart=$(kube_get managedcharts.management.cattle.io fleet-local harvester) || exit 1
  if [ "$(jq -r '.spec.values.ingress.enabled' <<<"$chart")" = false ] || ! harvester_ingress_exists; then
    pre_generation=$(jq -r '.status.observedGeneration' <<<"$chart")
    patch=$(mktemp --suffix=.yaml)
    printf 'spec:\n  values:\n    ingress:\n      enabled: true\n' >"$patch"
    update_managedchart_patch_file_annotations "$patch" "$REPO_HARVESTER_CHART_VERSION"
    update_managedchart_patch_file_unpause "$patch"
    update_managedchart_patch_file_timeoutseconds "$patch" fleet-local harvester
    kubectl patch managedcharts.management.cattle.io harvester -n fleet-local --patch-file "$patch" --type merge
    rm -f "$patch"
    wait_managed_chart fleet-local harvester "$REPO_HARVESTER_CHART_VERSION" "$pre_generation" ready
  fi
  wait_for 300 "Ingress harvester-system/harvester" harvester_ingress_exists
  kubectl delete ingresses rancher-expose -n cattle-system --ignore-not-found

  # A new value of upgrade-patched makes Harvester's setting controller apply the TLSStore again.
  secret=$(ingress_tls_secret) || migration_fail "cannot read the ssl-certificates Setting"
  if ! tls_store_serves "$secret"; then
    kubectl patch settings.harvesterhci.io ssl-certificates --type merge \
      -p "{\"metadata\":{\"annotations\":{\"harvesterhci.io/upgrade-patched\":\"$HARVESTER_UPGRADE_NAME-$(date +%s)\"}}}"
    wait_for 300 "TLSStore cattle-system/default to serve $secret" tls_store_serves "$secret"
  fi

  detect_harvester_vip
  [ -n "$HARVESTER_VIP" ] || migration_fail "cannot find the VIP"
  # The certificate must chain to the copied CA, unless it is the user's own.
  if [ "$secret" = tls-harvester-ingress ]; then
    ca=$(kube_get secrets cattle-system tls-harvester-ingress-ca) || exit 1
    ca_file=$(mktemp --suffix=.crt)
    jq -j '.data["tls.crt"] | @base64d' <<<"$ca" >"$ca_file"
    tls=(--cacert "$ca_file")
  fi
  wait_for 300 "Harvester to serve the UI at https://$HARVESTER_VIP" harvester_serves_ui "${tls[@]}"
  [ -z "$ca_file" ] || rm -f "$ca_file"
  migration_log "Harvester serves the UI at https://$HARVESTER_VIP/dashboard/"
}

SYSTEM_AGENT_PLAN=harvester-disable-system-agent

# The steps that disable rancher-system-agent on a node, for a Plan. They keep
# /var/lib/rancher/agent/images, which the RKE2 upgrade reads, and fail when the agent still runs
# or RKE2 restarted. The pgrep pattern does not match the script's own command line.
DISABLE_SYSTEM_AGENT_SCRIPT='
rke2_started() { systemctl show -p ActiveEnterTimestamp --value rke2-server rke2-agent; }
before=$(rke2_started)
i=0
while [ -e /var/lib/rancher/agent/interlock/applyinator-active ] && [ "$i" -lt 60 ]; do
  sleep 5
  i=$((i + 1))
done
systemctl disable --now rancher-system-agent.service || true
rm -f /etc/systemd/system/rancher-system-agent.service /etc/systemd/system/rancher-system-agent.env \
  /etc/default/rancher-system-agent /etc/sysconfig/rancher-system-agent
rm -rf /etc/systemd/system/rancher-system-agent.service.d /run/systemd/system/rancher-system-agent.service.d
systemctl daemon-reload
systemctl reset-failed rancher-system-agent.service 2>/dev/null || true
rm -f /opt/rancher-system-agent/bin/rancher-system-agent /opt/rancher-system-agent/bin/rancher-system-agent-uninstall.sh \
  /usr/local/bin/rancher-system-agent /usr/local/bin/rancher-system-agent-uninstall.sh
rm -rf /etc/rancher/agent /var/lib/rancher/agent/rancher2_connection_info.json /var/lib/rancher/agent/work \
  /var/lib/rancher/agent/applied /var/lib/rancher/agent/interlock /var/lib/rancher/agent/tmp \
  /var/lib/rancher/agent/plans /var/lib/rancher/capr
if systemctl is-active --quiet rancher-system-agent.service || pgrep -f "rancher-system-agen[t] sentinel" >/dev/null; then
  echo "rancher-system-agent still runs" >&2
  exit 1
fi
if [ "$(rke2_started)" != "$before" ]; then
  echo "RKE2 restarted" >&2
  exit 1
fi
'

# record_get KEY prints a data key of the migration record, or nothing.
record_get() {
  local record
  record=$(kube_get configmaps "$MIGRATION_NAMESPACE" "$MIGRATION_CONFIGMAP") || exit 1
  jq -r --arg key "$1" '.data[$key] // ""' <<<"${record:-null}"
}

# record_set KEY VALUE adds a data key to the migration record.
record_set() {
  kubectl patch configmaps "$MIGRATION_CONFIGMAP" -n "$MIGRATION_NAMESPACE" --type merge \
    -p "$(jq -cn --arg key "$1" --arg value "$2" '{data: {($key): $value}}')" >/dev/null
}

# migration_stopped_rancher tells whether this upgrade's migration began to stop Rancher. It does so
# only after every step that Rancher's controllers deliver, so a rerun of the Job skips those
# steps: they are done, and no controller would act on them again before the charts are adopted.
migration_stopped_rancher() {
  [ "$(record_get rancherStoppedBy)" = "$HARVESTER_UPGRADE_NAME" ]
}

rancher_pods_gone() {
  local pods
  pods=$(kube_list pods cattle-system) || exit 1
  [ "$(jq '[.[] | select(.metadata.labels.app == "rancher")] | length' <<<"$pods")" = 0 ]
}

# Stop the embedded Rancher, and the node agent that only Rancher drives.
# Each part checks what it needs before and what it leaves after.
migrate_rancher_stop_rancher() {
  local record external rancher apiservices nodes count left
  embedded_rancher_present || return 0
  record=$(kube_get configmaps "$MIGRATION_NAMESPACE" "$MIGRATION_CONFIGMAP") || exit 1
  [ -n "$record" ] || migration_fail "the preflight record $MIGRATION_NAMESPACE/$MIGRATION_CONFIGMAP is missing"
  external=$(jq -r '.data.externalRancher' <<<"$record")
  harvester_ingress_exists || migration_fail "the harvester Ingress is missing, so Rancher still serves the UI"
  [ -z "$(kube_get ingresses cattle-system rancher-expose)" ] || migration_fail "rancher-expose still routes the UI to Rancher"
  migration_stopped_rancher || record_set rancherStoppedBy "$HARVESTER_UPGRADE_NAME"

  # Stop Rancher, then delete its APIService at once: an APIService without a backend blocks every
  # namespace deletion, and Rancher creates it again while it runs.
  rancher=$(kube_get deployments cattle-system rancher) || exit 1
  # Rancher is installed with this annotation, and Rancher's own scale-available controller, which
  # runs in the pods being stopped, scales the Deployment back up to it. Without the annotation it
  # leaves the Deployment alone.
  if jq -e '.metadata.annotations // {} | has("management.cattle.io/scale-available")' <<<"$rancher" >/dev/null; then
    kubectl annotate deployments rancher -n cattle-system management.cattle.io/scale-available-
  fi
  if [ "$(jq -r '.spec.replicas' <<<"$rancher")" != 0 ]; then
    kubectl scale deployments rancher -n cattle-system --replicas=0
  fi
  wait_for 600 "the Rancher pods to stop" rancher_pods_gone
  kubectl delete apiservices v1.ext.cattle.io --ignore-not-found
  kubectl delete services imperative-api-extension -n cattle-system --ignore-not-found
  # Only an aggregated APIService has a service. The others are the Local ones that kube-apiserver
  # registers for each CRD group, such as v1.helm.cattle.io, and they stay.
  apiservices=$(kube_list apiservices) || exit 1
  left=$(jq -r '[.[] | select((.metadata.name | endswith(".cattle.io")) and .spec.service != null) | .metadata.name] | join(" ")' <<<"$apiservices")
  [ -z "$left" ] || migration_fail "Rancher's APIServices remain: $left"

  # Once Service rancher is gone, the cattle-cluster-agent of an external Rancher serves that
  # Rancher itself (W3 C15, C16).
  kubectl delete services rancher rancher-internal -n cattle-system --ignore-not-found

  # Rancher's Plans would install the agent again. stv-aggregation holds the URL and token of an
  # external Rancher, which cattle-cluster-agent writes only when it starts, so it stays then.
  kubectl delete plans.upgrade.cattle.io system-agent-upgrader system-agent-upgrader-windows -n cattle-system --ignore-not-found
  if [ "$external" != true ]; then
    kubectl delete secrets stv-aggregation -n cattle-system --ignore-not-found
  fi
  for left in "services rancher" "services rancher-internal" "plans.upgrade.cattle.io system-agent-upgrader" \
    "plans.upgrade.cattle.io system-agent-upgrader-windows"; do
    [ -z "$(kube_get ${left% *} cattle-system ${left#* })" ] || migration_fail "cattle-system ${left/ //} remains"
  done

  # The node phase must find no agent that could apply a CAPR plan.
  nodes=$(kube_list nodes) || exit 1
  count=$(jq '[.[] | select(.metadata.labels["harvesterhci.io/managed"] == "true")] | length' <<<"$nodes")
  run_node_plan "$SYSTEM_AGENT_PLAN" '{"harvesterhci.io/managed":"true"}' "$((count > 0 ? count : 1))" 900 "$DISABLE_SYSTEM_AGENT_SCRIPT"
  kubectl delete plans.upgrade.cattle.io "$SYSTEM_AGENT_PLAN" -n cattle-system --ignore-not-found

  # Hooks off: Rancher's chart hooks remove more than the release. The webhook applies its
  # configurations itself, so they can outlive the release.
  if helm status rancher-webhook -n cattle-system >/dev/null 2>&1; then
    helm uninstall rancher-webhook -n cattle-system --no-hooks
  fi
  kubectl delete validatingwebhookconfigurations rancher.cattle.io --ignore-not-found
  kubectl delete mutatingwebhookconfigurations rancher.cattle.io --ignore-not-found
  kubectl label namespaces default harvesterhci.io/rancher-migration-probe=true --dry-run=server >/dev/null ||
    migration_fail "namespace updates still fail after rancher-webhook is gone"
  migration_log "the embedded Rancher, its APIService, rancher-webhook and every rancher-system-agent are stopped"
}

# line_value LINES KEY prints the value of KEY in sorted "key<TAB>value" lines.
line_value() {
  jq -rR --arg key "$2" 'split("\t") | select(.[0] == $key) | .[1]' <<<"$1"
}

SYSTEM_CHARTS_NAMESPACE=kube-system
# The releases that Rancher installed and that Harvester's HelmCharts of the same name take over.
ADOPTED_RELEASES="fleet-crd fleet mcc-local-managed-system-upgrade-controller"
HELMCHART_TIMEOUT=${HELMCHART_TIMEOUT:-900}

# system_helmcharts prints, as a JSON array, the HelmCharts that a fresh install of this release
# applies from 13-system-charts.yaml. harvester-installer renders that same template.
system_helmcharts() {
  [ -n "$REPO_FLEET_CHART_VERSION" ] && [ -n "$REPO_SUC_CHART_VERSION" ] ||
    migration_fail "the release file has no fleetChart or systemUpgradeControllerChart"
  harvester-installer render-system-charts --harvester-chart-version "$REPO_HARVESTER_CHART_VERSION" \
    --fleet-chart-version "$REPO_FLEET_CHART_VERSION" --suc-chart-version "$REPO_SUC_CHART_VERSION" \
    --system-default-registry "$REPO_RANCHER_SYSTEM_DEFAULT_REGISTRY" |
    yq -o=json -I=0 '[.resources[] | select(.kind == "HelmChart")]' -
}

# The spec fields of a HelmChart that the template sets. A field it leaves out must be unset.
HELMCHART_FIELDS='{chart, version, repo, targetNamespace, createNamespace, failurePolicy, forceConflicts, valuesContent}'

# apply_helmchart CHART creates the HelmChart in JSON, or merge-patches it when its spec differs.
# A merge patch keeps the fields that the vendored helm-controller types do not know.
apply_helmchart() {
  local chart=$1 name current manifest
  name=$(jq -r '.metadata.name' <<<"$chart")
  current=$(kube_get helmcharts.helm.cattle.io "$SYSTEM_CHARTS_NAMESPACE" "$name") || exit 1
  if [ -z "$current" ]; then
    manifest=$(mktemp --suffix=.json)
    printf '%s\n' "$chart" >"$manifest"
    kubectl create -f "$manifest" >/dev/null
    rm -f "$manifest"
    migration_log "created HelmChart $SYSTEM_CHARTS_NAMESPACE/$name"
    return 0
  fi
  if [ "$(jq -cS ".spec | $HELMCHART_FIELDS" <<<"$current")" = "$(jq -cS ".spec | $HELMCHART_FIELDS" <<<"$chart")" ] &&
    jq -e --argjson want "$chart" '(.metadata.labels // {}) as $have
      | $want.metadata.labels // {} | to_entries | all(.value == $have[.key])' <<<"$current" >/dev/null; then
    return 0
  fi
  kubectl patch helmcharts.helm.cattle.io "$name" -n "$SYSTEM_CHARTS_NAMESPACE" --type merge \
    -p "$(jq -c "{metadata: {labels: .metadata.labels}, spec: (.spec | $HELMCHART_FIELDS)}" <<<"$chart")" >/dev/null
  migration_log "updated HelmChart $SYSTEM_CHARTS_NAMESPACE/$name"
}

# release_state NAMESPACE NAME prints "REVISION STATUS CHART-VERSION" of a helm release, or nothing.
# helm get metadata prints all three in helm v3.13 and later and in helm v4, whose status JSON has
# no chart.
release_state() {
  local out
  out=$(helm get metadata "$2" -n "$1" -o json 2>/dev/null) || return 0
  jq -r '"\(.revision) \(.status) \(.version)"' <<<"$out"
}

# release_deployed NAMESPACE NAME VERSION AFTER succeeds when the release runs chart VERSION in a
# deployed revision newer than AFTER.
release_deployed() {
  local revision status version
  read -r revision status version <<<"$(release_state "$1" "$2")"
  [ -n "$revision" ] && [ "$revision" -gt "$4" ] && [ "$status" = deployed ] && [ "$version" = "$3" ]
}

# wait_helmchart CHART AFTER waits until helm-controller deployed the HelmChart's release in a
# revision newer than AFTER.
wait_helmchart() {
  local chart=$1 after=$2 name namespace version
  name=$(jq -r '.metadata.name' <<<"$chart")
  namespace=$(jq -r '.spec.targetNamespace' <<<"$chart")
  version=$(jq -r '.spec.version' <<<"$chart")
  wait_for "$HELMCHART_TIMEOUT" "release $namespace/$name to run chart version $version" \
    release_deployed "$namespace" "$name" "$version" "$after"
  migration_log "release $namespace/$name runs chart version $version ($(release_state "$namespace" "$name"))"
}

deployment_available() {
  local deployment
  deployment=$(kube_get deployments "$1" "$2") || exit 1
  [ "$(jq -r '.status.availableReplicas // 0' <<<"${deployment:-null}")" -ge 1 ]
}

# chart_adoption_state prints what the adoption must leave as it is, as sorted "key<TAB>value"
# lines: each mcc-* Bundle's generation, its BundleDeployment's deploymentID, and the clientID of
# the fleet Cluster fleet-local/local.
chart_adoption_state() {
  local bundles deployments cluster
  bundles=$(kube_list bundles.fleet.cattle.io fleet-local) || exit 1
  deployments=$(kube_list bundledeployments.fleet.cattle.io) || exit 1
  cluster=$(kube_get clusters.fleet.cattle.io fleet-local local) || exit 1
  {
    jq -r '.[] | select(.metadata.name | startswith("mcc-")) | "bundle/\(.metadata.name)/generation\t\(.metadata.generation)"' <<<"$bundles"
    jq -r '.[] | (.metadata.labels // {}) as $l
      | select($l["fleet.cattle.io/bundle-namespace"] == "fleet-local" and ($l["fleet.cattle.io/bundle-name"] // "" | startswith("mcc-")))
      | "bundledeployment/\($l["fleet.cattle.io/bundle-name"])/deploymentID\t\(.spec.deploymentID)"' <<<"$deployments"
    [ -z "$cluster" ] || jq -r '"fleetcluster/fleet-local/local/clientID\t\(.spec.clientID)"' <<<"$cluster"
  } | LC_ALL=C sort
}

# chart_adoption_baseline CHARTS sets CHARTS_BASELINE to the state before the adoption, with the
# revision of each release that Harvester takes over. The record keeps it, so a rerun compares
# with the first state. It writes the record outside a command substitution, where bash would
# ignore a failed write.
chart_adoption_baseline() {
  local release namespace revision status version
  CHARTS_BASELINE=$(record_get chartsBaseline) || exit 1
  [ -z "$CHARTS_BASELINE" ] || return 0
  CHARTS_BASELINE=$(
    chart_adoption_state
    for release in $ADOPTED_RELEASES; do
      namespace=$(jq -r --arg name "$release" '.[] | select(.metadata.name == $name) | .spec.targetNamespace' <<<"$1")
      read -r revision status version <<<"$(release_state "$namespace" "$release")"
      printf 'release/%s/%s/revision\t%s\n' "$namespace" "$release" "${revision:-0}"
    done | LC_ALL=C sort
  ) || exit 1
  record_set chartsBaseline "$CHARTS_BASELINE"
}

fleet_took_over_local_cluster() {
  local cluster
  cluster=$(kube_get clusters.fleet.cattle.io fleet-local local) || exit 1
  jq -e '.spec.kubeConfigSecret == "local-cluster"
    and (.status.conditions // [] | any(.type == "Ready" and .status == "True"))' <<<"${cluster:-null}" >/dev/null
}

# Harvester takes over from Rancher what keeps delivering its charts: the ManagedChart
# controller, fleet and the system-upgrade-controller. Rancher must be stopped, so
# that two ManagedChart controllers never share the mcc-bundle apply set. The adoption changes no
# ManagedChart, and so no Bundle: only fleet-controller, fleet-agent and the new controller start.
# Without the embedded Rancher it applies the same HelmCharts, so an upgrade between releases
# without Rancher moves them to this release's charts.
migrate_rancher_adopt_charts() {
  local charts chart name namespace baseline state after problems="" rancher=false line key want got sucgen
  charts=$(system_helmcharts) || migration_fail "cannot render the system HelmCharts of this release"
  [ "$(jq length <<<"$charts")" -gt 0 ] || migration_fail "this release renders no system HelmCharts"

  if embedded_rancher_present; then
    rancher=true
    rancher_pods_gone || migration_fail "Rancher still runs, and two ManagedChart controllers must not run together"
    chart_adoption_baseline "$charts"
    baseline=$CHARTS_BASELINE
    sucgen=$(jq -r '.metadata.generation // ""' <<<"$(kube_get deployments cattle-system system-upgrade-controller)")
  fi

  # The controller first, then fleet-crd before fleet, then SUC.
  for name in harvester-managedchart-controller fleet-crd fleet mcc-local-managed-system-upgrade-controller; do
    chart=$(jq -c --arg name "$name" '.[] | select(.metadata.name == $name)' <<<"$charts")
    [ -n "$chart" ] || migration_fail "this release renders no HelmChart $name"
    namespace=$(jq -r '.spec.targetNamespace' <<<"$chart")
    after=0
    if [ "$rancher" = true ]; then
      after=$(line_value "$baseline" "release/$namespace/$name/revision")
    fi
    apply_helmchart "$chart"
    wait_helmchart "$chart" "${after:-0}"
    case $name in
    harvester-managedchart-controller)
      wait_for 300 "Deployment $namespace/$name to be available" deployment_available "$namespace" "$name"
      ;;
    fleet)
      # With bootstrap on, standalone fleet manages fleet-local/local in place of Rancher.
      wait_for 600 "fleet to manage the fleet Cluster fleet-local/local" fleet_took_over_local_cluster
      ;;
    mcc-local-managed-system-upgrade-controller)
      wait_for 300 "the system-upgrade-controller to be available" deployment_available cattle-system system-upgrade-controller
      ;;
    esac
  done

  [ "$rancher" = true ] || return 0
  # The checks of the adoption. Each one names what differs.
  state=$(chart_adoption_state) || exit 1
  while IFS= read -r line; do
    key=${line%%$'\t'*}
    want=${line#*$'\t'}
    case $key in
    release/*)
      namespace=${key#release/}
      name=${namespace#*/}
      name=${name%/revision}
      namespace=${namespace%%/*}
      got=$(release_state "$namespace" "$name")
      if [ "$want" != 0 ] && [ "${got%% *}" != "$((want + 1))" ]; then
        problems+="release $namespace/$name is at revision ${got%% *}, not $((want + 1))"$'\n'
      fi
      ;;
    *)
      got=$(line_value "$state" "$key")
      [ "$got" = "$want" ] || problems+="$key is ${got:-gone}, it was $want before the adoption"$'\n'
      ;;
    esac
  done <<<"$baseline"
  if [ -n "$problems" ]; then
    while IFS= read -r line; do
      [ -z "$line" ] || echo "[rancher-migration] adoption: $line" >&2
    done <<<"$problems"
    migration_fail "the chart adoption changed what it must keep"
  fi
  if [ -n "$sucgen" ] && [ "$sucgen" != "$(jq -r '.metadata.generation // ""' <<<"$(kube_get deployments cattle-system system-upgrade-controller)")" ]; then
    migration_log "WARNING: the system-upgrade-controller Deployment changed, so its pod restarted"
  fi
  migration_log "Harvester's HelmCharts run the ManagedChart controller, fleet and the system-upgrade-controller; every mcc-* Bundle is unchanged"
}

# The finalizers of Rancher's, CAPI's and turtles' controllers, which stopped and never remove
# them. orphan and foregroundDeletion belong to the garbage collector and stay.
JQ_STOPPED_FINALIZER='def stopped_finalizer: test("cattle\\.io/|cluster\\.x-k8s\\.io");'

# strip_finalizers RESOURCE NAMESPACE NAME [FINALIZER] removes one named finalizer, or every
# finalizer of a stopped controller, with a JSON patch that tests each value before it removes it.
strip_finalizers() {
  local obj patch
  obj=$(kube_get "$1" "$2" "$3") || exit 1
  [ -n "$obj" ] || return 0
  patch=$(jq -c --arg only "${4:-}" "$JQ_STOPPED_FINALIZER"'
    [.metadata.finalizers // [] | to_entries | reverse[]
      | select(if $only == "" then (.value | stopped_finalizer) else .value == $only end)
      | {op: "test", path: "/metadata/finalizers/\(.key)", value: .value},
        {op: "remove", path: "/metadata/finalizers/\(.key)"}]' <<<"$obj")
  [ "$patch" = "[]" ] || kubectl patch "$1" "$3" ${2:+-n "$2"} --type json -p "$patch" >/dev/null
}

object_gone() {
  [ -z "$(kube_get "$1" "$2" "$3")" ]
}

# remove_object RESOURCE NAMESPACE NAME CASCADE deletes an object whose controller stopped: it
# starts the deletion, so the cascade is set, then strips the finalizers that block it.
remove_object() {
  [ -n "$(kube_get "$1" "$2" "$3")" ] || return 0
  kubectl delete "$1" "$3" ${2:+-n "$2"} --ignore-not-found --wait=false --cascade="$4" >/dev/null
  strip_finalizers "$1" "$2" "$3"
  wait_for 120 "$1 ${2:+$2/}$3 to be deleted" object_gone "$1" "$2" "$3"
}

# The groups of CAPI and turtles, whose CRDs the migration removes with their objects.
JQ_CAPI_GROUP='def capi_group: . == "cluster.x-k8s.io" or endswith(".cluster.x-k8s.io") or . == "turtles-capi.cattle.io";'

# remove_crds JQ-SELECT removes every CRD that the jq filter selects, with its objects: no
# conversion webhook, no finalizer of a stopped controller, then the CRD.
remove_crds() {
  local crds crd objects line
  crds=$(kube_list customresourcedefinitions) || exit 1
  for crd in $(jq -r "$1"' | .metadata.name' <<<"$crds"); do
    # A CRD whose conversion webhook ran in a stopped controller fails every request that needs a
    # conversion. Its objects go with it, so the API server only has to change their apiVersion.
    if [ "$(jq -r --arg name "$crd" '.[] | select(.metadata.name == $name) | .spec.conversion.strategy // "None"' <<<"$crds")" = Webhook ]; then
      kubectl patch customresourcedefinitions "$crd" --type merge -p '{"spec":{"conversion":{"strategy":"None","webhook":null}}}' >/dev/null
    fi
    objects=$(kube_list "$crd") || exit 1
    while IFS=$'\t' read -r line; do
      [ -z "$line" ] || strip_finalizers "$crd" "${line%%/*}" "${line#*/}"
    done <<<"$(jq -r "$JQ_STOPPED_FINALIZER"'.[] | select(.metadata.finalizers // [] | any(stopped_finalizer))
      | "\(.metadata.namespace // "")/\(.metadata.name)"' <<<"$objects")"
    kubectl delete customresourcedefinitions "$crd" --ignore-not-found --wait=false >/dev/null
  done
  for crd in $(jq -r "$1"' | .metadata.name' <<<"$crds"); do
    wait_for 120 "CRD $crd to be deleted" object_gone customresourcedefinitions "" "$crd"
  done
}

# delete_namespaces NAME... deletes the Namespaces and waits until they are gone.
delete_namespaces() {
  local ns
  for ns in "$@"; do
    [ -z "$(kube_get namespaces "" "$ns")" ] || kubectl delete namespaces "$ns" --ignore-not-found --wait=false >/dev/null
  done
  for ns in "$@"; do
    wait_for 300 "Namespace $ns to be deleted" object_gone namespaces "" "$ns"
  done
}

# scale_namespace_to_zero NAMESPACE scales every Deployment in it to 0 and waits for its pods.
scale_namespace_to_zero() {
  local deployments name
  deployments=$(kube_list deployments "$1") || exit 1
  for name in $(jq -r '.[] | select(.spec.replicas != 0) | .metadata.name' <<<"$deployments"); do
    kubectl scale deployments "$name" -n "$1" --replicas=0 >/dev/null
  done
  wait_for 300 "the pods in $1 to stop" namespace_has_no_pods "$1"
}

namespace_has_no_pods() {
  local pods
  pods=$(kube_list pods "$1") || exit 1
  [ "$(jq length <<<"$pods")" = 0 ]
}

# The CAPR and provisioning objects that the migration deletes, as "resource namespace" pairs.
CAPR_OBJECTS="rkebootstraps.rke.cattle.io fleet-local
custommachines.rke.cattle.io fleet-local
rkecontrolplanes.rke.cattle.io fleet-local
rkeclusters.rke.cattle.io fleet-local
clusters.provisioning.cattle.io fleet-local
clusterregistrationtokens.management.cattle.io local"

# The kinds whose objects the garbage collector would delete after a CAPR object, and where those
# may live: Rancher's machinery in fleet-local, local and cattle-system, and cluster RBAC.
DEPENDENT_KINDS="secrets configmaps serviceaccounts roles.rbac.authorization.k8s.io rolebindings.rbac.authorization.k8s.io
clusterroles.rbac.authorization.k8s.io clusterrolebindings.rbac.authorization.k8s.io namespaces deployments
clusters.management.cattle.io clusters.fleet.cattle.io bundles.fleet.cattle.io managedcharts.management.cattle.io"

# dependents_report UIDS NAMESPACES prints, for every object that the garbage collector would delete
# after the objects with the UIDS (a JSON array), "kind namespace/name<TAB>allowed|needed"
# per line. Rancher's own Secrets, ConfigMaps, service accounts and RBAC in the
# NAMESPACES (a JSON array), and cluster RBAC, are allowed. Everything else the cluster needs.
dependents_report() {
  local kind objects
  for kind in $DEPENDENT_KINDS; do
    objects=$(kube_list "$kind") || exit 1
    jq -r --arg kind "$kind" --argjson uids "$1" --argjson namespaces "$2" '.[]
      | select(.metadata.ownerReferences // [] | any(.uid as $u | $uids | index($u)))
      | (.metadata.namespace // "") as $ns
      | "\($kind) \(if $ns == "" then "" else $ns + "/" end)\(.metadata.name)\t\(
          if ($kind | test("^(secrets|configmaps|serviceaccounts|roles|rolebindings)")) and ($namespaces | index($ns))
            and ($kind + "/" + $ns + "/" + .metadata.name) != "secrets/fleet-local/local-rke-state" then "allowed"
          elif ($kind | test("^cluster(roles|rolebindings)\\.")) then "allowed"
          else "needed" end)"' <<<"$objects"
  done
}

# refuse_needed_dependents REPORT WHAT logs each dependent of a dependents_report, and fails before
# anything is deleted when one of them is needed.
refuse_needed_dependents() {
  local line needed
  while IFS= read -r line; do
    [ -z "$line" ] || migration_log "the garbage collector deletes ${line%$'\t'*} (${line##*$'\t'})"
  done <<<"$1"
  needed=$(grep $'\tneeded$' <<<"$1" | cut -f1 | paste -sd, - || true)
  [ -z "$needed" ] || migration_fail "$2 would delete what the cluster needs: $needed"
}

# capr_dependents_problems prints the dependents_report of the CAPR objects and logs it, so the
# list can be compared with the live cluster.
capr_dependents_problems() {
  local uids="[]" resource namespace objects
  while read -r resource namespace; do
    objects=$(kube_list "$resource" "$namespace") || exit 1
    uids=$(jq -c --argjson objects "$objects" '. + [$objects[].metadata.uid]' <<<"$uids")
  done <<<"$CAPR_OBJECTS"
  dependents_report "$uids" '["fleet-local", "local", "cattle-system"]'
}

# node_state prints, per node, its UID and whether it is cordoned, as sorted "key<TAB>value" lines.
node_state() {
  local nodes
  nodes=$(kube_list nodes) || exit 1
  jq -r '.[] | "node/\(.metadata.name)/uid\t\(.metadata.uid)", "node/\(.metadata.name)/unschedulable\t\(.spec.unschedulable // false)"' <<<"$nodes" | LC_ALL=C sort
}

# Remove turtles, CAPI and CAPR, which migrate_rancher_freeze_capi froze and no controller drives
# any more. Nothing that runs can drain or delete a node, or remove an
# etcd member, while their objects go. The fleet Cluster no longer uses local-kubeconfig, the
# Secret that the provisioning Cluster owns, since migrate_rancher_adopt_charts.
migrate_rancher_remove_capi() {
  local cluster dependents before after machines name kind crds crd nodes problems="" members etcd line key want
  embedded_rancher_present || return 0
  rancher_pods_gone || migration_fail "Rancher still runs, and deleting CAPR objects would make it remove etcd members"
  cluster=$(kube_get clusters.fleet.cattle.io fleet-local local) || exit 1
  [ -z "$cluster" ] || [ "$(jq -r '.spec.kubeConfigSecret' <<<"$cluster")" = local-cluster ] ||
    migration_fail "fleet still reaches the local cluster through local-kubeconfig, which goes with the provisioning Cluster"

  dependents=$(capr_dependents_problems) || exit 1
  refuse_needed_dependents "$dependents" "deleting the CAPR objects"

  before=$(record_get capiRemovalBaseline) || exit 1
  if [ -z "$before" ]; then
    before=$(node_state) || exit 1
    record_set capiRemovalBaseline "$before"
  fi

  # Turtles first, because it would scale capi-controller-manager back up (W1 C14).
  scale_namespace_to_zero cattle-turtles-system
  scale_namespace_to_zero cattle-capi-system
  for kind in validatingwebhookconfigurations mutatingwebhookconfigurations; do
    for name in $(jq -r '.[] | select((.metadata.name | startswith("capi-")) or (.metadata.labels // {} | has("cluster.x-k8s.io/provider"))) | .metadata.name' <<<"$(kube_list "$kind")"); do
      kubectl delete "$kind" "$name" --ignore-not-found >/dev/null
    done
  done
  # Without the conversion webhook, requests on CAPI objects fail until their CRDs convert by
  # apiVersion alone. Nothing else reads them, and they go in this step.
  crds=$(kube_list customresourcedefinitions) || exit 1
  for crd in $(jq -r "$JQ_CAPI_GROUP"'.[] | select((.spec.group | capi_group) and .spec.conversion.strategy == "Webhook") | .metadata.name' <<<"$crds"); do
    kubectl patch customresourcedefinitions "$crd" --type merge -p '{"spec":{"conversion":{"strategy":"None","webhook":null}}}' >/dev/null
  done

  # Orphan deletions keep what CAPI owns, and only CAPI's own finalizers go.
  if [ -n "$(kube_get clusters.cluster.x-k8s.io fleet-local local)" ]; then
    kubectl delete clusters.cluster.x-k8s.io local -n fleet-local --ignore-not-found --wait=false --cascade=orphan >/dev/null
    strip_finalizers clusters.cluster.x-k8s.io fleet-local local cluster.cluster.x-k8s.io
    wait_for 120 "CAPI Cluster fleet-local/local to be deleted" object_gone clusters.cluster.x-k8s.io fleet-local local
  fi
  machines=$(kube_list machines.cluster.x-k8s.io fleet-local) || exit 1
  for name in $(jq -r '.[].metadata.name' <<<"$machines"); do
    kubectl delete machines.cluster.x-k8s.io "$name" -n fleet-local --ignore-not-found --wait=false --cascade=orphan >/dev/null
    strip_finalizers machines.cluster.x-k8s.io fleet-local "$name" machine.cluster.x-k8s.io
    wait_for 120 "CAPI Machine fleet-local/$name to be deleted" object_gone machines.cluster.x-k8s.io fleet-local "$name"
  done
  remove_crds "$JQ_CAPI_GROUP"'.[] | select(.spec.group | capi_group)'
  if helm status rancher-turtles -n cattle-turtles-system >/dev/null 2>&1; then
    helm uninstall rancher-turtles -n cattle-turtles-system --no-hooks
  fi
  for kind in clusterroles clusterrolebindings; do
    for name in $(jq -r '.[] | select(.metadata.labels["cluster.x-k8s.io/provider"] == "cluster-api") | .metadata.name' <<<"$(kube_list "$kind")"); do
      kubectl delete "$kind" "$name" --ignore-not-found >/dev/null
    done
  done
  delete_namespaces cattle-capi-system cattle-turtles-system

  # CAPR and provisioning objects go with the default propagation: the garbage collector takes
  # their plan Secrets and service accounts, which the check above allows (W1 7.1).
  while read -r resource namespace; do
    for name in $(jq -r '.[].metadata.name' <<<"$(kube_list "$resource" "$namespace")"); do
      remove_object "$resource" "$namespace" "$name" background
    done
  done <<<"$CAPR_OBJECTS"
  # The UI reads the management Cluster local, so it stays without Rancher's finalizers.
  strip_finalizers clusters.management.cattle.io "" local
  # Nothing removes this finalizer since this release dropped the node remove controller.
  for name in $(jq -r '.[] | select(.metadata.finalizers // [] | index("wrangler.cattle.io/node-remove-controller")) | .metadata.name' <<<"$(kube_list nodes)"); do
    strip_finalizers nodes "" "$name" wrangler.cattle.io/node-remove-controller
  done

  # Postconditions: the nodes, their cordon state and the etcd members are as they were, and the
  # cluster token's source stays until the migration is done.
  after=$(node_state) || exit 1
  while IFS= read -r line; do
    key=${line%%$'\t'*}
    want=${line#*$'\t'}
    got=$(line_value "$after" "$key")
    [ "$got" = "$want" ] || problems+="$key is ${got:-gone}, it was $want"$'\n'
  done <<<"$before"
  nodes=$(kube_list nodes) || exit 1
  line=$(jq -r '.[] | select(.metadata.annotations // {} | has("etcd.rke2.cattle.io/remove")) | "node \(.metadata.name) has a pending etcd member removal"' <<<"$nodes")
  [ -z "$line" ] || problems+="$line"$'\n'
  etcd=$(record_get baseline) || exit 1
  etcd=$(jq -rR 'select(startswith("etcd/"))' <<<"$etcd" | LC_ALL=C sort)
  if [ -n "$etcd" ]; then
    members=$(etcd_member_lines) || exit 1
    members=$(LC_ALL=C sort <<<"$members")
    if [ -z "$members" ]; then
      migration_log "WARNING: cannot list the etcd members to compare them with the baseline"
    elif [ "$members" != "$etcd" ]; then
      problems+="the etcd members are $(tr '\t\n' '= ' <<<"$members"), they were $(tr '\t\n' '= ' <<<"$etcd")"$'\n'
    fi
  fi
  [ -n "$(kube_get secrets fleet-local local-rke-state)" ] || problems+="fleet-local/local-rke-state is gone"$'\n'
  if [ -n "$problems" ]; then
    while IFS= read -r line; do
      [ -z "$line" ] || echo "[rancher-migration] CAPI removal: $line" >&2
    done <<<"$problems"
    migration_fail "removing CAPI and CAPR changed the nodes or the etcd members"
  fi
  migration_log "turtles, CAPI and CAPR are removed; the nodes and the etcd members are unchanged"
}

# The CRD names and globs that a cluster without Rancher keeps, from hack/rancher-free.
RANCHER_FREE_ALLOWED_CRDS=${RANCHER_FREE_ALLOWED_CRDS:-/usr/local/share/rancher-migration/allowed-crds.txt}

# The groups of Rancher's CRDs, as invariants.sh checks them.
JQ_RANCHER_GROUP='def rancher_group: . == "cattle.io" or endswith(".cattle.io") or . == "cluster.x-k8s.io" or endswith(".cluster.x-k8s.io");'
# What CAPI, CAPR and provisioning need. An external Rancher's agent may use every other group.
JQ_CAPR_GROUP='def capr_group: IN("provisioning.cattle.io", "rke.cattle.io", "rke-machine.cattle.io", "rke-machine-config.cattle.io", "turtles-capi.cattle.io", "cluster.x-k8s.io") or endswith(".cluster.x-k8s.io");'

# rancher_crds_to_remove EXTERNAL prints the names of the Rancher CRDs that allowed-crds.txt does
# not keep. On a cluster that an external Rancher imported, its agent runs Rancher in agent mode,
# which needs most of them, so only the CAPI, CAPR and provisioning ones go.
rancher_crds_to_remove() {
  local crds name pattern keep
  local -a allowed=()
  [ -r "$RANCHER_FREE_ALLOWED_CRDS" ] || migration_fail "cannot read $RANCHER_FREE_ALLOWED_CRDS"
  while IFS= read -r pattern; do
    pattern=${pattern%%#*}
    pattern=${pattern//[[:space:]]/}
    [ -z "$pattern" ] || allowed+=("$pattern")
  done <"$RANCHER_FREE_ALLOWED_CRDS"
  crds=$(kube_list customresourcedefinitions) || exit 1
  for name in $(jq -r --arg external "$1" "$JQ_RANCHER_GROUP$JQ_CAPR_GROUP"'.[]
    | select(.spec.group | rancher_group) | select($external != "true" or (.spec.group | capr_group)) | .metadata.name' <<<"$crds"); do
    keep=false
    for pattern in "${allowed[@]}"; do
      # shellcheck disable=SC2053 # the entry is a glob
      if [[ $name == $pattern ]]; then
        keep=true
        break
      fi
    done
    [ "$keep" = true ] || echo "$name"
  done
}

# The Namespaces that only Rancher used.
RANCHER_NAMESPACES="local cattle-global-data cattle-global-nt cattle-ui-plugin-system cattle-provisioning-capi-system cattle-tokens"

# rancher_namespaces_to_remove EXTERNAL prints the Rancher Namespaces to delete. Rancher's password
# Secrets go once Harvester holds admin's credential, and the impersonation Namespace stays
# for an external Rancher.
rancher_namespaces_to_remove() {
  local admin
  echo "$RANCHER_NAMESPACES"
  admin=$(kube_get secrets "$MIGRATION_NAMESPACE" harvester-admin) || exit 1
  if [ -n "$admin" ] && jq -e '(.data.password // "") != "" and (.data.username // "" | @base64d) == "admin"' <<<"$admin" >/dev/null; then
    echo cattle-local-user-passwords
  else
    migration_log "WARNING: $MIGRATION_NAMESPACE/harvester-admin holds no admin password, so cattle-local-user-passwords stays" >&2
  fi
  [ "$1" = true ] || echo cattle-impersonation-system
}

# rancher_critical_users prints the pods that run with Rancher's PriorityClass.
rancher_critical_users() {
  local pods
  pods=$(kube_list pods) || exit 1
  jq -r '[.[] | select(.spec.priorityClassName == "rancher-critical") | "\(.metadata.namespace)/\(.metadata.name)"] | join(" ")' <<<"$pods"
}

# keep_rancher_critical recreates PriorityClass rancher-critical from the record when pods still
# run with it. The rancher release deletes it with the release, and a new pod of such an owner
# would be rejected without it.
keep_rancher_critical() {
  local saved users manifest
  saved=$(record_get rancherCriticalPriorityClass) || exit 1
  [ -n "$saved" ] || return 0
  [ -z "$(kube_get priorityclasses.scheduling.k8s.io "" rancher-critical)" ] || return 0
  users=$(rancher_critical_users) || exit 1
  [ -n "$users" ] || return 0
  manifest=$(mktemp --suffix=.json)
  printf '%s\n' "$saved" >"$manifest"
  kubectl create -f "$manifest" >/dev/null
  rm -f "$manifest"
  migration_log "kept PriorityClass rancher-critical for $users"
}

namespace_deleted() {
  [ -z "$(kube_get namespaces "" "$1")" ]
}

# Remove what is left of the embedded Rancher: its release without hooks, its CRDs except
# the ones that a cluster without Rancher keeps, and its Namespaces.
# The release is gone after the first run, so a rerun finds the rest through the record.
migrate_rancher_remove_release() {
  local external users saved crds names dependents uids="[]" crd objects namespaces ns status
  [ -n "$(kube_get configmaps "$MIGRATION_NAMESPACE" "$MIGRATION_CONFIGMAP")" ] || return 0
  external=$(record_get externalRancher) || exit 1
  [ -z "$(kube_get deployments cattle-system cattle-cluster-agent)" ] || external=true

  if helm status rancher -n cattle-system >/dev/null 2>&1; then
    rancher_pods_gone || migration_fail "Rancher still runs"
    [ -z "$(kube_get clusters.provisioning.cattle.io fleet-local local)" ] ||
      migration_fail "the provisioning Cluster fleet-local/local remains, so CAPR is not removed yet"
    users=$(rancher_critical_users) || exit 1
    if [ -n "$users" ] && [ -z "$(record_get rancherCriticalPriorityClass)" ]; then
      saved=$(kube_get priorityclasses.scheduling.k8s.io "" rancher-critical) || exit 1
      [ -z "$saved" ] || record_set rancherCriticalPriorityClass "$(jq -c '{apiVersion: "scheduling.k8s.io/v1", kind: "PriorityClass",
        metadata: {name: .metadata.name}, value, description, preemptionPolicy, globalDefault} | with_entries(select(.value != null))' <<<"$saved")"
    fi
    # The hooks would uninstall fleet and SUC with it (W1 C9).
    helm uninstall rancher -n cattle-system --no-hooks
  fi
  keep_rancher_critical

  namespaces=$(rancher_namespaces_to_remove "$external") || exit 1
  names=$(rancher_crds_to_remove "$external") || exit 1
  if [ -n "$names" ]; then
    for crd in $names; do
      objects=$(kube_list "$crd") || exit 1
      uids=$(jq -c --argjson objects "$objects" '. + [$objects[].metadata.uid]' <<<"$uids")
    done
    # The Namespaces that go anyway may hold dependents too.
    dependents=$(dependents_report "$uids" "$(jq -cn --arg ns "fleet-local cattle-system $namespaces" '[$ns | splits("\\s+")] | map(select(. != ""))')") || exit 1
    refuse_needed_dependents "$dependents" "deleting Rancher's CRDs"
    remove_crds ".[] | select(.metadata.name | IN($(jq -rRn '[inputs] | map(tojson) | join(", ")' <<<"$names")))"
  fi

  for ns in $namespaces; do
    [ -z "$(kube_get namespaces "" "$ns")" ] || kubectl delete namespaces "$ns" --ignore-not-found --wait=false >/dev/null
  done
  for ns in $namespaces; do
    if ! (wait_for 300 "Namespace $ns to be deleted" namespace_deleted "$ns"); then
      status=$(kube_get namespaces "" "$ns") || exit 1
      migration_fail "Namespace $ns is stuck: $(jq -r '[.status.conditions // [] | .[] | select(.status == "True") | .message] | join("; ")' <<<"${status:-null}")"
    fi
  done
  migration_log "the rancher release, Rancher's CRDs and its Namespaces are removed"
}
