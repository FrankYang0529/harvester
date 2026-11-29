#!/bin/bash -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
UPGRADE_TMP_DIR="/tmp/upgrade"

source $SCRIPT_DIR/lib.sh
source $SCRIPT_DIR/migrate_rancher.sh

# The default RKE2 failurePolicy is `reinstall`.
# Recreating the NAD CRD can cause all VM networking to be lost.
patch_rke2_multus_config() {
  echo "Check and patch rke2-multus failurePolicy to abort, to avoid a reinstall of the chart and recreation of the NAD CRD."

  local name="rke2-multus"
  local namespace="kube-system"
  local manifest="$UPGRADE_TMP_DIR/rke2-multus-helmchartconfig.yaml"

  mkdir -p "$UPGRADE_TMP_DIR"

  # 1. Prepare Manifest
  cat > "$manifest" <<EOF
apiVersion: helm.cattle.io/v1
kind: HelmChartConfig
metadata:
  name: $name
  namespace: $namespace
spec:
  failurePolicy: abort
EOF

  # 2. Check if the resource exists
  local EXIT_CODE=0
  # Using a global variable to ensure EXIT_CODE is captured correctly under 'set -e'
  rke2_multus_chart_config_output=$(kubectl get helmchartconfig "$name" -n "$namespace" 2>&1) || EXIT_CODE=$?

  if [[ $EXIT_CODE -ne 0 ]]; then
    if [[ "$rke2_multus_chart_config_output" == *"NotFound"* || "$rke2_multus_chart_config_output" == *"not found"* ]]; then
      echo "Resource '$name' not found. Creating..."
      kubectl apply -f "$manifest"
      echo "Waiting 10s for RKE2 controller to sync new config..."
      sleep 10
      # When 'kubectl apply' is successful, we don't check helm-install job;
      # RKE2 controller ensures the HelmChartConfig is used.
      return 0
    else
      # Catch critical errors (RBAC, API timeouts, etc.)
      echo "CRITICAL ERROR: kubectl check failed with: $rke2_multus_chart_config_output EXIT_CODE:$EXIT_CODE"
      return 1
    fi
  fi

  # 3. Resource exists, check current policy
  local current_policy
  current_policy=$(kubectl get helmchartconfig "$name" -n "$namespace" -o jsonpath='{.spec.failurePolicy}' 2>/dev/null || echo "unset")

  if [[ "$current_policy" != "abort" ]]; then
    echo "Current policy is '$current_policy'. Patching to 'abort'..."
    kubectl patch helmchartconfig "$name" -n "$namespace" \
      --type merge -p '{"spec":{"failurePolicy":"abort"}}'
    echo "Waiting 10s for RKE2 controller to sync patch..."
    sleep 10
    # When 'kubectl patch' is successful, we don't check helm-install job;
    # RKE2 controller ensures the HelmChartConfig is used.
  else
    echo "Verified: failurePolicy is already 'abort'. No action required."
  fi
}

pre_upgrade_manifest() {
  if [ -e "/usr/local/share/migrations/upgrade_manifests/${UPGRADE_PREVIOUS_VERSION}/pre-hook.sh" ]; then
    echo "Executing ${UPGRADE_PREVIOUS_VERSION} pre-hook..."
    # Use source to pass current shell's variables to target script
    source "/usr/local/share/migrations/upgrade_manifests/${UPGRADE_PREVIOUS_VERSION}/pre-hook.sh"
  fi

  if [[ "$UPGRADE_PREVIOUS_VERSION" =~ ^v1\.9\.[0-9]+$ ]]; then
    # The hook only exists under v1.9.0, but the patch applies to every v1.9.x
    source "/usr/local/share/migrations/upgrade_manifests/v1.9.0/pre-hook.sh"
    patch_harvester_vm_migration_details_dashboard
  fi

  # Safety Gate: Ensure rke2-multus helmchart failurePolicy is 'abort' before proceeding.
  # Since 'set -e' is active, any failure here will safely halt the upgrade
  # to prevent potential NAD CRD deletion and VM networking loss.
  patch_rke2_multus_config
}

# Preserve the current overcommit-config value before upgrade.
# The new version lowers the default storage overcommit from 200% to 100%.
# For users who never customized the setting (value is empty), we pin the
# current default so their effective configuration is not silently changed.
preserve_overcommit_config() {
  if [[ ! "$UPGRADE_PREVIOUS_VERSION" =~ ^v1\.7\.[0-9]$ ]]; then
    echo "Skip migrate overcommit config if you are not upgrade from v1.7.x, current version: $UPGRADE_PREVIOUS_VERSION"
    return
  fi
  local setting_name="overcommit-config"
  local setting_json
  setting_json=$(kubectl get settings.harvesterhci.io "$setting_name" -o json 2>/dev/null) || {
    echo "Warning: failed to get $setting_name setting, skipping preservation"
    return 0
  }

  local current_value
  current_value=$(echo "$setting_json" | jq -r '.value // empty')

  if [ -n "$current_value" ]; then
    echo "overcommit-config already has a customized value, skipping preservation"
    return 0
  fi

  local default_value
  default_value=$(echo "$setting_json" | jq -r '.default // empty')

  if [ -z "$default_value" ]; then
    echo "Warning: overcommit-config has no default value, skipping preservation"
    return 0
  fi

  echo "Preserving current overcommit-config default as explicit value: $default_value"
  local patch_json
  patch_json=$(jq -n --arg v "$default_value" '{"value": $v}')
  kubectl patch settings.harvesterhci.io "$setting_name" --type merge -p "$patch_json"
}

wait_managed_chart() {
  namespace=$1
  name=$2
  version=$3
  generation=$4
  state=$5

  echo "Waiting for ManagedChart $namespace/$name from generation $generation"
  echo "Target version: $version, Target state: $state"

  while [ true ]; do
    current_chart=$(kubectl get managedcharts.management.cattle.io $name -n $namespace -o yaml)
    current_version=$(echo "$current_chart" | yq e '.spec.version' -)
    current_observed_generation=$(echo "$current_chart" | yq e '.status.observedGeneration' -)
    current_state=$(echo "$current_chart" | yq e '.status.display.state' -)
    current_ready_clusters=$(echo "$current_chart" | yq e '.status.display.readyClusters' -)
    current_unavailable=$(echo "$current_chart" | yq e '.status.unavailable' -)
    echo "Current version: $current_version, Current ready clusters: $current_ready_clusters, Current state: $current_state, Current generation: $current_observed_generation, Current unavailable: $current_unavailable"

    if [ "$current_version" = "$version" ]; then
      if [ "$current_observed_generation" -gt "$generation" ]; then
        summary_state=$(echo "$current_chart" | yq e ".status.summary.$state" -)
        if [ "$summary_state" = "1" -a "$current_unavailable" = "0" ]; then
          break
        fi
      fi
    fi

    sleep 5
    echo "Sleep for 5 seconds to retry"
  done
}

wait_managedchart_ready() {
  local chart=$1
  if [[ -z $chart ]]; then
    echo "no target managedchart, skip wait"
  fi;

  # wait at most 60 seconds
  echo "wait managedchart $chart to be ready"
  local i=0
  while [[ "$i" -lt 30 ]]; do
    local ready=$(kubectl get managedchart -n fleet-local $chart -ojsonpath="{.status.summary.ready}")
    if [ -z "$ready" ]; then
      echo "chart is not found, continue"
      sleep 2
      i=$((i + 1))
    else
      if [ "$ready" = "0" ]; then
        echo " ready is 0, continue"
        sleep 2
        i=$((i + 1))
      else
        echo " ready is $ready"
        break
      fi
    fi
    unset ready
  done
}

wait_kubevirt() {
  # Wait for kubevirt to be upgraded
  namespace=$1
  name=$2
  version=$3

  echo "Waiting for KubeVirt to upgrade to $version..."
  while [ true ]; do
    kubevirt=$(kubectl get kubevirts.kubevirt.io $name -n $namespace -o yaml)

    current_phase=$(echo "$kubevirt" | yq e '.status.phase' -)
    current_target_version=$(echo "$kubevirt" | yq e '.status.observedKubeVirtVersion' -)

    if [ "$current_target_version" = "$version" ]; then
      if [ "$current_phase" = "Deployed" ]; then
        break
      fi
    fi

    echo "KubeVirt current version: $current_target_version, target version: $version"
    sleep 5
  done
}

wait_longhorn_manager() {
  echo "Waiting for longhorn-manager to be upgraded..."

  lm_repo=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.image.longhorn.manager.repository)
  lm_tag=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.image.longhorn.manager.tag)
  # Ref: https://github.com/longhorn/longhorn/pull/12269, now we need to check global.imageRegistry first
  # Check global.imageRegistry first; if not set, fall back to the longhorn-manager registry value.
  lm_registry=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.global.imageRegistry)
  if [ -z "$lm_registry" ] || [ "$lm_registry" = "null" ]; then
    lm_registry=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.image.longhorn.manager.registry)
  fi
  # registry should be the mandatory field in later version, but still need to check here
  if [ -z "$lm_registry" ] || [ "$lm_registry" = "null" ]; then
    lm_image="${lm_repo}:${lm_tag}"
  else
    lm_image="${lm_registry}/${lm_repo}:${lm_tag}"
  fi
  local node_count=$(kubectl get nodes --selector=harvesterhci.io/managed=true,node-role.harvesterhci.io/witness!=true -o json | jq -r '.items | length')

  while [ true ]; do
    lm_ds_ready=0
    lm_ds_image=$(kubectl get daemonset longhorn-manager -n longhorn-system -o jsonpath='{.spec.template.spec.containers[0].image}')

    if [ "$lm_ds_image" = "$lm_image" ]; then
      lm_ds_ready=$(kubectl get daemonset longhorn-manager -n longhorn-system -o jsonpath='{.status.numberReady}')
      if [ $lm_ds_ready -eq $node_count ]; then
        break
      fi
    fi

    echo "Waiting for longhorn-manager to be upgraded ($lm_ds_ready/$node_count)..."
    sleep 10
  done
}

wait_longhorn_instance_manager_aio() {
  local node_count=$(kubectl get nodes --selector=harvesterhci.io/managed=true,node-role.harvesterhci.io/witness!=true -o json | jq -r '.items | length')
  if [ $node_count -lt 2 ]; then
    echo "Skip waiting instance-manager (aio), node count: $node_count"
    return
  fi

  im_repo=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.image.longhorn.instanceManager.repository)
  im_tag=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.image.longhorn.instanceManager.tag)
  # Prefer global.imageRegistry; if empty, fall back to instance-manager-specific registry
  im_registry=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.global.imageRegistry)
  if [ -z "$im_registry" ] || [ "$im_registry" = "null" ]; then
    im_registry=$(helm get values harvester -n harvester-system -a -o json | jq -r .longhorn.image.longhorn.instanceManager.registry)
  fi
  # registry should be the mandatory field in later version, but still need to check here
  if [ -z "$im_registry" ] || [ "$im_registry" = "null" ]; then
    im_image="${im_repo}:${im_tag}"
  else
    im_image="${im_registry}/${im_repo}:${im_tag}"
  fi

  # Get instance-manager-image checksum
  # reference: https://github.com/longhorn/longhorn-manager/blob/2ec649c35486d782731982c9dff1db41c9031c99/types/types.go#L429
  im_image_checksum="${im_image//\//-}" # replace all / with -
  im_image_checksum="${im_image_checksum/:/-}" # replace : with -
  im_image_checksum=$(echo -n "$im_image_checksum" | openssl dgst -sha512 | awk '{print $2}')
  im_image_checksum="imi-${im_image_checksum:0:8}"

  # Wait for instance-manager (aio) pods upgraded to new version first.
  kubectl get nodes.longhorn.io -n longhorn-system -o json | jq -r '.items[].metadata.name' | while read -r node; do
    echo "Checking instance-manager (aio) pod on node $node with image checksum $im_image_checksum ..."
    check_instance_manager $node $im_image $im_image_checksum "v1"

    v2EngineEnabled=$(kubectl get settings.harvesterhci.io longhorn-v2-data-engine-enabled -o yaml | yq e '.value' -)
    if [ "$v2EngineEnabled" = "true" ]; then
      # check instance-manager (aio) is running with v2 engine
      check_instance_manager $node $im_image $im_image_checksum "v2"
    fi
  done
}

check_instance_manager() {
  local node="$1"
  local im_image="$2"
  local im_image_checksum="$3"
  local data_engine="$4"

  while [ true ]; do
    im_count=$(kubectl get instancemanager.longhorn.io --selector=longhorn.io/node=$node,longhorn.io/instance-manager-type=aio,longhorn.io/data-engine=$data_engine,longhorn.io/instance-manager-image=$im_image_checksum -n longhorn-system -o json | jq -r '.items | length')
    if [ "$im_count" != "1" ]; then
      echo "instance-manager (aio)($data_engine) (image=$im_image) count is not 1 on node $node, will retry..."
      sleep 5
      continue
    fi

    im_status=$(kubectl get instancemanager.longhorn.io --selector=longhorn.io/node=$node,longhorn.io/instance-manager-type=aio,longhorn.io/data-engine=$data_engine,longhorn.io/instance-manager-image=$im_image_checksum -n longhorn-system -o json | jq -r '.items[0].status.currentState')
    if [ "$im_status" != "running" ]; then
      echo "instance-manager (aio)($data_engine) (image=$im_image) state is not running on node $node, will retry..."
      sleep 5
      continue
    fi

    echo "Checking instance-manager (aio)($data_engine) (image=$im_image) on node $node OK."
    break
  done
}

wait_longhorn_upgrade() {
  echo "Waiting for LH settling down..."
  wait_longhorn_manager
  wait_longhorn_instance_manager_aio
}

get_cluster_repo_index_download_time() {
  local output_type=$1
  local repo_name=${2:-harvester-charts}
  local iso_time=$(kubectl get clusterrepos.catalog.cattle.io "$repo_name" -ojsonpath='{.status.downloadTime}')

  if [ "$output_type" = "epoch" ]; then
    date -d"${iso_time}" +%s
  else
    echo $iso_time
  fi
}

# Force refresh a clusterrepo catalog index by setting forceUpdate to a past timestamp
# See https://github.com/rancher/rancher/blob/47c22388c5451c74f55e162d1e60b4e6dcfd0800/pkg/controllers/dashboard/helm/repo.go#L290-L294
# for why this would trigger a force upgrade
force_refresh_clusterrepo() {
  local repo_name=$1
  echo "Force refreshing clusterrepo $repo_name catalog index..."

  # ensure the clusterrepo exists
  until kubectl get clusterrepos.catalog.cattle.io "$repo_name" &>/dev/null; do
    echo "Waiting for clusterrepo $repo_name to exist..."
    sleep 5
  done

  # ensure .status.downloadTime is not empty
  local last_repo_download_time
  while true; do
    last_repo_download_time=$(get_cluster_repo_index_download_time "" "$repo_name")
    [[ -n "$last_repo_download_time" ]] && break
    echo "Waiting for clusterrepo $repo_name to have a downloadTime..."
    sleep 5
  done

  local force_update_time=$(date -d"${last_repo_download_time} + 1 seconds" --iso-8601=seconds)
  # Sleep 1 sec to ensure force_update_time is always in the past
  sleep 1

  kubectl patch clusterrepos.catalog.cattle.io "$repo_name" --type merge -p "{\"spec\":{\"forceUpdate\":\"$force_update_time\"}}"

  local force_update_epoch=$(date -d"${force_update_time}" +%s)
  while true; do
    local current_epoch
    current_epoch=$(get_cluster_repo_index_download_time epoch "$repo_name")
    echo "Current clusterrepo $repo_name catalog index download time: $current_epoch  force update time: $force_update_epoch"
    if [[ -n "$current_epoch" ]] && [[ "$current_epoch" -ge "$force_update_epoch" ]]; then
      break
    fi
    echo "Waiting for clusterrepo $repo_name catalog index update..."
    sleep 5
  done
  echo "Clusterrepo $repo_name catalog index updated."
}

upgrade_harvester_cluster_repo() {
  echo "Upgrading Harvester Cluster Repo"

  mkdir -p $UPGRADE_TMP_DIR/harvester_cluster_repo
  cd $UPGRADE_TMP_DIR/harvester_cluster_repo

  # Prime releases publish the image under the Harvester registry's
  # "harvester" repository; see harvester_cluster_repo_image in scripts/lib/image.
  local cluster_repo_image="rancher/harvester-cluster-repo:$REPO_OS_VERSION"
  if [ -n "$REPO_HARVESTER_SYSTEM_DEFAULT_REGISTRY" ]; then
    cluster_repo_image="$REPO_HARVESTER_SYSTEM_DEFAULT_REGISTRY/harvester/harvester-cluster-repo:$REPO_OS_VERSION"
  fi

  cat >cluster_repo.yaml <<EOF
spec:
  template:
    spec:
      containers:
        - name: httpd
          image: $cluster_repo_image
EOF
  kubectl patch deployment harvester-cluster-repo -n cattle-system --patch-file ./cluster_repo.yaml --type strategic

  until kubectl -n cattle-system rollout status -w deployment/harvester-cluster-repo; do
    echo "Waiting for harvester-cluster-repo deployment ready..."
    sleep 5
  done

  # Only the embedded Rancher reads the ClusterRepo, and only while it runs. Without it, the type
  # is gone.
  if [ -n "$(kubectl get clusterrepos.catalog.cattle.io harvester-charts --ignore-not-found -o name 2>/dev/null)" ] &&
    ! migration_stopped_rancher; then
    force_refresh_clusterrepo harvester-charts
  fi
}

ensure_ingress_class_name() {
  if [ -z "$(kubectl -n cattle-system get ingress rancher-expose --ignore-not-found -o name)" ]; then
    echo "No rancher-expose Ingress, the harvester chart's own Ingress serves the UI"
    return 0
  fi
  echo "Ensuring existing rancher-expose Ingress has ingress class name specified"

  INGRESS_CLASS_NAME=$(kubectl -n cattle-system get ingress rancher-expose -o jsonpath='{.spec.ingressClassName}' || true)
  if [ -n "$INGRESS_CLASS_NAME" ]; then
    echo "The ingress class name of the rancher-expose Ingress has been set: $INGRESS_CLASS_NAME"
    return 0
  fi

  # find out the default ingress class with the annotation "ingressclass.kubernetes.io/is-default-class"
  # if more than one, take the oldest; if no matches, set it to "nginx"
  DEFAULT_INGRESS_CLASS=$(kubectl get ingressclasses --sort-by=.metadata.creationTimestamp -o yaml | yq '.items[] | select(.metadata.annotations | has("ingressclass.kubernetes.io/is-default-class")) | .metadata.name' | head -n 1 || true)
  DEFAULT_INGRESS_CLASS=${DEFAULT_INGRESS_CLASS:-nginx}

  cat > rancher-expose.yaml <<EOF
spec:
  ingressClassName: "$DEFAULT_INGRESS_CLASS"
EOF

  echo "Setting the ingress class name $DEFAULT_INGRESS_CLASS for rancher-expose Ingress"
  kubectl -n cattle-system patch ingress rancher-expose --patch-file ./rancher-expose.yaml --type=merge
}

patch_longhorn_settings() {
  # set Longhorn default settings with Harvester expected values, only when they are not set in managedchart and LH uses the default value
  local target=$1
  local EXIT_CODE=0
  # yq returns 'Error: no matches found' if an item is not found
  yq -e '.spec.values.longhorn.defaultSettings.nodeDrainPolicy' $target || EXIT_CODE=$?
  if [ $EXIT_CODE != 0 ]; then
    local ndp=$(kubectl get setting.longhorn.io -n longhorn-system node-drain-policy -ojsonpath="{.value}")
    if [ $ndp == "block-if-contains-last-replica" ]; then
      echo "patch longhorn nodeDrainPolicy to allow-if-replica-is-stopped"
      yq '.spec.values.longhorn.defaultSettings.nodeDrainPolicy = "allow-if-replica-is-stopped"' -i $target
    else
      # user may set it from LH UI
      echo "longhorn nodeDrainPolicy $ndp is not the default value, do not patch"
    fi
  else
    echo "longhorn nodeDrainPolicy has been set in managedchart, do not patch again"
  fi

  EXIT_CODE=0
  yq -e '.spec.values.longhorn.defaultSettings.detachManuallyAttachedVolumesWhenCordoned' $target || EXIT_CODE=$?
  if [ $EXIT_CODE != 0 ]; then
    local dma=$(kubectl get setting.longhorn.io -n longhorn-system detach-manually-attached-volumes-when-cordoned  -ojsonpath="{.value}")
    if [ $dma == "false" ]; then
      echo "patch longhorn detachManuallyAttachedVolumesWhenCordoned to true"
      yq '.spec.values.longhorn.defaultSettings.detachManuallyAttachedVolumesWhenCordoned = true' -i $target
    else
      # user may set it from LH UI
      echo "longhorn detachManuallyAttachedVolumesWhenCordoned $dma is not the default value, do not patch"
    fi
  else
    echo "longhorn detachManuallyAttachedVolumesWhenCordoned has been set in managedchart, do not patch again"
  fi

  EXIT_CODE=0
  local value=$(yq -e -r '.spec.values.longhorn.defaultSettings.concurrentAutomaticEngineUpgradePerNodeLimit' $target) || EXIT_CODE=$?
  if [ $EXIT_CODE = 0 ]; then
    # this works even if it's already a string, because the `yq` above gives us the unquoted value
    echo "patch longhorn concurrentAutomaticEngineUpgradePerNodeLimit to string"
    yq ".spec.values.longhorn.defaultSettings.concurrentAutomaticEngineUpgradePerNodeLimit = \"$value\"" -i $target
  fi

  echo "longhorn related config"
  yq -e '.spec.values.longhorn' $target || echo "fail to get info .spec.values.longhorn"
}

upgrade_managedchart_harvester_crd() {
  echo "Upgrading Harvester CRD managedchart fleet-local/harvester-crd"

  local pre_generation_harvester_crd=$(kubectl get managedcharts.management.cattle.io harvester-crd -n fleet-local -o=jsonpath='{.status.observedGeneration}')

  local hcpatch=harvester-crd-patch.yaml
  cat >${hcpatch} <<EOF
spec:
  version: ${REPO_HARVESTER_CHART_VERSION}
EOF

  update_managedchart_patch_file_annotations ${hcpatch} $REPO_HARVESTER_CHART_VERSION
  update_managedchart_patch_file_unpause ${hcpatch}
  # use a new timeoutSeconds to ensure the observedGeneration is updated
  update_managedchart_patch_file_timeoutseconds ${hcpatch} fleet-local harvester-crd
  echo "The final content of harvester-crd patch file"
  cat ${hcpatch}

  # wait until managedchart harvester-crd is ready first, it is used by managedchart harvester
  echo "Upgrading..."
  kubectl patch managedcharts.management.cattle.io harvester-crd -n fleet-local --patch-file ./${hcpatch} --type merge
  #pause_managed_chart harvester-crd "false"  // replaced by above patch file
  wait_managed_chart fleet-local harvester-crd $REPO_HARVESTER_CHART_VERSION $pre_generation_harvester_crd ready
}

# update values to disable workload live migration. The managedchart is unpaused to propogate the change.
# pause the managedchart again for real harvester managedchart upgrade later.
disable_kubevirt_workload_live_migration() {
  echo "Checking KubeVirt workload live migration settings"

  local chart_yaml
  chart_yaml=$(kubectl get managedcharts.management.cattle.io harvester -n fleet-local -o yaml)

  # Use tojson to get a clean JSON representation: "null" if key absent, "[]" if empty, or the actual value
  local methods_json
  methods_json=$(echo "$chart_yaml" | yq e '.spec.values.kubevirt.spec.workloadUpdateStrategy.workloadUpdateMethods | tojson' -)

  # Backup original value to the upgrade annotation (only write once for idempotency).
  # Must check key existence rather than the value, because a legitimate backup value of "null"
  # (meaning the key was absent before the upgrade) is indistinguishable from a missing annotation
  # when using plain yq value extraction (both produce the string "null").
  local annotation_key="harvesterhci.io/kubevirt-workload-update-methods"
  local annotation_exists
  annotation_exists=$(kubectl get upgrades.harvesterhci.io "$HARVESTER_UPGRADE_NAME" -n harvester-system -o yaml | \
    yq e "(.metadata.annotations // {}) | has(\"$annotation_key\")" -)
  if [ "$annotation_exists" != "true" ]; then
    echo "Backing up workloadUpdateMethods value '$methods_json' to upgrade annotation"
    kubectl annotate upgrades.harvesterhci.io "$HARVESTER_UPGRADE_NAME" -n harvester-system \
      "${annotation_key}=${methods_json}"
  fi

  if [ "$methods_json" = "[]" ]; then
    echo "KubeVirt workloadUpdateMethods is already empty. No patching needed."
    return 0
  fi

  echo "KubeVirt workloadUpdateMethods is '$methods_json'. Patching to []..."

  local pre_generation
  pre_generation=$(echo "$chart_yaml" | yq e '.status.observedGeneration' -)

  local current_version
  current_version=$(echo "$chart_yaml" | yq e '.spec.version' -)

  local hpatch=harvester-kubevirt-wum.yaml
  cat >${hpatch} <<EOF
spec:
  values:
    kubevirt:
      spec:
        workloadUpdateStrategy:
          workloadUpdateMethods: []
EOF

  update_managedchart_patch_file_annotations ${hpatch} ${current_version}
  update_managedchart_patch_file_unpause ${hpatch}
  update_managedchart_patch_file_timeoutseconds ${hpatch} fleet-local harvester
  echo "The final content of harvester kubevirt workload update methods patch file"
  cat ${hpatch}

  echo "Patching..."
  kubectl patch managedcharts.management.cattle.io harvester -n fleet-local --patch-file ./${hpatch} --type merge
  wait_managed_chart fleet-local harvester "$current_version" "$pre_generation" ready

  echo "Pause the harvester managedchart for later upgrade"
  pause_managed_chart harvester "true"
}

upgrade_managedchart_harvester() {
  echo "Upgrading Harvester managedchart fleet-local/harvester"

  local hpatch=harvester.yaml
  cat >${hpatch} <<EOF
apiVersion: management.cattle.io/v3
kind: ManagedChart
metadata:
  name: harvester
  namespace: fleet-local
EOF

  kubectl get managedcharts.management.cattle.io -n fleet-local harvester -o yaml | yq e '{"spec": .spec}' - >>${hpatch}
  pre_generation_harvester=$(kubectl get managedcharts.management.cattle.io harvester -n fleet-local -o=jsonpath='{.status.observedGeneration}')

  upgrade_managed_chart_from_version $UPGRADE_PREVIOUS_VERSION harvester ${hpatch}
  NEW_VERSION=$REPO_HARVESTER_CHART_VERSION yq e '.spec.version = strenv(NEW_VERSION)' ${hpatch} -i
  # While the embedded Rancher serves the UI through rancher-expose, the chart's own Ingress stays
  # off. The migration turns it on when it moves the UI to Harvester.
  if [ -n "$(kubectl -n cattle-system get ingress rancher-expose --ignore-not-found -o name)" ]; then
    yq e '.spec.values.ingress.enabled = false' -i ${hpatch}
  fi

  local sc=$(kubectl get sc -o json | jq '.items[] | select(.metadata.annotations."storageclass.kubernetes.io/is-default-class" == "true" and .metadata.name != "harvester-longhorn")')
  if [ -n "$sc" ] && [ "$UPGRADE_PREVIOUS_VERSION" != "v1.0.3" ]; then
      yq e '.spec.values.storageClass.defaultStorageClass = false' -i ${hpatch}
  fi

  patch_longhorn_settings ${hpatch}

  update_managedchart_patch_file_annotations ${hpatch} $REPO_HARVESTER_CHART_VERSION
  update_managedchart_patch_file_unpause ${hpatch}
  update_managedchart_patch_file_timeoutseconds ${hpatch} fleet-local harvester
  echo "The final content of harvester patch file"
  cat ${hpatch}

  echo "Upgrading..."
  kubectl apply -f ./${hpatch}
  # pause_managed_chart harvester "false"  // replaced by above patch file
  wait_managed_chart fleet-local harvester $REPO_HARVESTER_CHART_VERSION $pre_generation_harvester ready

  wait_kubevirt harvester-system kubevirt $REPO_KUBEVIRT_VERSION
}

upgrade_harvester() {
  mkdir -p $UPGRADE_TMP_DIR/harvester
  cd $UPGRADE_TMP_DIR/harvester

  upgrade_managedchart_harvester_crd
  upgrade_managedchart_harvester
}

upgrade_managedchart_monitoring_crd() {
  local nm=rancher-monitoring-crd
  local mpatch=${nm}-patch.yaml
  echo "Upgrading Managedchart ${nm} to ${REPO_MONITORING_CHART_VERSION}"

  local pre_generation=$(kubectl get managedcharts.management.cattle.io ${nm} -n fleet-local -o=jsonpath='{.status.observedGeneration}')

  mkdir -p $UPGRADE_TMP_DIR/monitoring
  cd $UPGRADE_TMP_DIR/monitoring

  cat >${mpatch} <<EOF
spec:
  version: ${REPO_MONITORING_CHART_VERSION}
EOF

  update_managedchart_patch_file_annotations ${mpatch} ${REPO_MONITORING_CHART_VERSION}
  update_managedchart_patch_file_unpause ${mpatch}
  # use a new timeoutSeconds to ensure the observedGeneration is updated
  update_managedchart_patch_file_timeoutseconds ${mpatch} fleet-local ${nm}
  echo "The final content of ${nm} patch file"
  cat ${mpatch}

  echo "Upgrading..."
  kubectl patch managedcharts.management.cattle.io ${nm} -n fleet-local --patch-file ${mpatch} --type merge
  wait_managed_chart fleet-local ${nm} ${REPO_MONITORING_CHART_VERSION} ${pre_generation} ready
}

upgrade_monitoring() {
  # from v1.2.0, only crd here, rancher-monitoring is upgraded in addons
  upgrade_managedchart_monitoring_crd
}

upgrade_managedchart_logging_crd() {
  local nm=rancher-logging-crd
  local lpatch=${nm}-patch.yaml
  echo "Upgrading Managedchart ${nm} to ${REPO_LOGGING_CHART_VERSION}"

  local pre_generation=$(kubectl get managedcharts.management.cattle.io ${nm} -n fleet-local -o=jsonpath='{.status.observedGeneration}')

  mkdir -p $UPGRADE_TMP_DIR/logging
  cd $UPGRADE_TMP_DIR/logging

  cat >${lpatch} <<EOF
spec:
  version: ${REPO_LOGGING_CHART_VERSION}
EOF

  update_managedchart_patch_file_annotations ${lpatch} ${REPO_LOGGING_CHART_VERSION}
  update_managedchart_patch_file_unpause ${lpatch}
  # use a new timeoutSeconds to ensure the observedGeneration is updated
  update_managedchart_patch_file_timeoutseconds ${lpatch} fleet-local ${nm}
  echo "The final content of ${nm} patch file"
  cat ${lpatch}

  echo "Upgrading..."
  kubectl patch managedcharts.management.cattle.io ${nm} -n fleet-local --patch-file ${lpatch} --type merge
  wait_managed_chart fleet-local ${nm} ${REPO_LOGGING_CHART_VERSION} ${pre_generation} ready
}

upgrade_logging_event_audit() {
  # from v1.2.0, only crd here, rancher-logging is upgraded in addons
  upgrade_managedchart_logging_crd
}

apply_extra_manifests()
{
  echo "Applying extra manifests"

  shopt -s nullglob

  # from v1.1.2, extra manifests are controlled by version
  # related files should be put under specific version path, e.g. extra_manifests/v1.1.3/some_manifest.yaml
  if [[ $(is_formal_release $UPGRADE_PREVIOUS_VERSION) = "true" ]] && [[ "$UPGRADE_PREVIOUS_VERSION" < "v1.1.2" ]]; then
    local rootpath="/usr/local/share/extra_manifests/untilv1.1.1"
  else
    local rootpath="/usr/local/share/extra_manifests/$UPGRADE_PREVIOUS_VERSION"
  fi

  if [ -d "$rootpath" ]; then
    for manifest in $rootpath/*.yaml; do
      echo "Apply $manifest"
      kubectl apply -f $manifest
    done
  else
    echo "No extra manifests in $rootpath to apply"
  fi

  shopt -u nullglob
}

upgrade_managed_chart_from_version() {
  version=$1
  chart_name=$2
  chart_manifest=$3

  if [ -e "/usr/local/share/migrations/managed_charts/${version}.sh" ]; then
    /usr/local/share/migrations/managed_charts/${version}.sh $chart_name $chart_manifest
  fi
}

pause_managed_chart() {
  chart=$1
  do_pause=$2

  mkdir -p $UPGRADE_TMP_DIR/pause
  cd $UPGRADE_TMP_DIR/pause
  cat >${chart}.yaml <<EOF
spec:
  paused: $do_pause
EOF
  kubectl patch managedcharts.management.cattle.io $chart -n fleet-local --patch-file ./${chart}.yaml --type merge
}

pause_all_charts() {
  local charts="harvester harvester-crd rancher-monitoring-crd rancher-logging-crd"
  for chart in $charts; do
    pause_managed_chart $chart "true"
  done
}

# NOTE: review in each release, add corresponding process
upgrade_addon_rancher_monitoring()
{
  echo "upgrade addon rancher-monitoring"

  # .spec.valuesContent has dynamic fields, cannot merge simply, review in each release
  # in v1.7.0 it has a few patches
  upgrade_addon_rancher_monitoring_with_patches $REPO_MONITORING_CHART_VERSION
}

# NOTE: review in each release, add corresponding process
upgrade_addon_rancher_logging()
{
  echo "upgrade addon rancher-logging"
  # .spec.valuesContent has dynamic fields, cannot merge simply, review in each release
  # the eventrouter image tag is aligned with Harvester tag, e.g. v1.5.1-rc3, v1.6.0
  upgrade_addon_rancher_logging_with_patch_eventrouter_image $REPO_LOGGING_CHART_VERSION $REPO_LOGGING_CHART_HARVESTER_EVENTROUTER_VERSION
}

upgrade_addons()
{
  wait_for_addons_crd
  addons="vm-import-controller pcidevices-controller harvester-seeder"
  for addon in $addons; do
    upgrade_addon $addon "harvester-system"
  done

  upgrade_addon descheduler "kube-system"

  # the rancher-monitoring and rancher-logging addon have flexible user-configurable fields
  # from v1.2.0, they are upgraded per following
  upgrade_addon_rancher_monitoring

  upgrade_addon_rancher_logging

  upgrade_nvidia_driver_toolkit_addon

  manage_kubeovn

  # Synchronize the metadata-derived stage/deprecation labels from every
  # manifest after all addon-specific upgrade paths complete.
  sync_addon_labels_from_manifests
}

reuse_vlan_cn() {
  [[ $UPGRADE_PREVIOUS_VERSION != "v1.0.3" ]] && return

  # delete finalizer
  kubectl get clusternetwork vlan -o yaml | yq '.metadata.finalizers = []' | kubectl apply -f -
}

upgrade_harvester_csi_rbac() {

  # only versions before v1.4.0 that upgrading to v1.4.0 need this patch
  if [[ ! "${UPGRADE_PREVIOUS_VERSION%%-rc*}" < "v1.4.0" ]]; then
    echo "Only versions before v1.4.0 need this patch."
    return
  fi

  if kubectl get clusterrole harvesterhci.io:csi-driver 2> /dev/null; then
    echo "Upgrade ClusterRole harvesterhci.io:csi-driver ..."

    cat <<EOF | kubectl apply -f -
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  labels:
    app.kubernetes.io/component: apiserver
    app.kubernetes.io/name: harvester
    app.kubernetes.io/part-of: harvester
  name: harvesterhci.io:csi-driver
rules:
- apiGroups:
  - storage.k8s.io
  resources:
  - storageclasses
  verbs:
  - get
  - list
  - watch
- apiGroups:
  - harvesterhci.io
  resources:
  - networkfilesystems
  - networkfilesystems/status
  verbs:
  - '*'
- apiGroups:
  - longhorn.io
  resources:
  - volumes
  - volumes/status
  verbs:
  - get
  - list
EOF
  else
    echo "ClusterRole harvesterhci.io:csi-driver not found, skip updating."
  fi
}

apply_extra_nonversion_manifests()
{
  shopt -s nullglob

  echo "Applying cdi manifests"

  for manifest in /usr/local/share/extra_manifests/cdi/*.yaml; do
      echo "Applying $manifest"
      kubectl apply -f "$manifest"
  done


  shopt -u nullglob
}

migrate_longhorn_v1beta1_crds() {

  # reference: https://longhorn.io/docs/1.10.0/important-notes/#upgrade
  # Harvester v1.6.x -> v1.7.x, Longhorn is upgraded from v1.9.x to v1.10.x
  echo "Checking if migrating Longhorn v1beta1 CRDs to v1beta2 is required, it only occurs from v1.6.x to v1.7.x upgrade"
  if [[ ! "$UPGRADE_PREVIOUS_VERSION" =~ ^v1\.6\.[0-9]$ ]]; then
    echo "Skip migrate longhorn v1beta1 CRDs with Harvester version $UPGRADE_PREVIOUS_VERSION"
    return
  fi

  # Temporarily disable the Longhorn webhook for CR validation
  echo "Temporarily disabling the Longhorn webhook validator..."
  kubectl patch validatingwebhookconfiguration longhorn-webhook-validator \
      --type=merge \
      -p "$(kubectl get validatingwebhookconfiguration longhorn-webhook-validator -o json | jq '.webhooks[0].rules |= map(if .apiGroups == ["longhorn.io"] and .resources == ["settings"] then .operations |= map(select(. != "UPDATE")) else . end)')"

  # Find and migrate CRDs with v1beta1 stored versions
  echo "Starting migration of CRDs that store v1beta1 resources to v1beta2"
  migration_time="$(date +%Y-%m-%dT%H:%M:%S)"
  crds=($(kubectl get crd -l app.kubernetes.io/name=longhorn -o json | jq -r '.items[] | select(.status.storedVersions | index("v1beta1")) | .metadata.name'))
  for crd in "${crds[@]}"; do
    echo "Migrating ${crd} ..."
    for name in $(kubectl -n longhorn-system get "$crd" -o jsonpath='{.items[*].metadata.name}'); do
      echo "migrating ${name} ..."
      kubectl patch "${crd}" "${name}" -n longhorn-system --type=merge -p='{"metadata":{"annotations":{"migration-time":"'"${migration_time}"'"}}}'
    done

    kubectl patch crd "${crd}" --type=merge -p '{"status":{"storedVersions":["v1beta2"]}}' --subresource=status
  done

  # Re-enable the Longhorn webhook
  echo "Re-enabling the CR validation webhook..."
  kubectl patch validatingwebhookconfiguration longhorn-webhook-validator \
      --type=merge \
      -p "$(kubectl get validatingwebhookconfiguration longhorn-webhook-validator -o json | jq '.webhooks[0].rules |= map(if .apiGroups == ["longhorn.io"] and .resources == ["settings"] then .operations |= (. + ["UPDATE"] | unique) else . end)')"
}

patch_rke2_traefik_config() {
  # This patch is only needed when the pre-upgrade cluster version is v1.8.*
  if [[ ! "$UPGRADE_PREVIOUS_VERSION" =~ ^v1\.8[.-][a-zA-Z0-9.-]+$ ]]; then
    echo "Skip check and apply of default rke2-traefik helm chart config: pre-upgrade version is not v1.8.x (actual: ${UPGRADE_PREVIOUS_VERSION})"
    return
  fi

  echo "Check and apply default rke2-traefik helm chart config"

  local name="rke2-traefik"
  local namespace="kube-system"
  local manifest="$UPGRADE_TMP_DIR/rke2-traefik-helmchartconfig.yaml"

  mkdir -p "$UPGRADE_TMP_DIR"

  # 1. Prepare Manifest
  cat > "$manifest" <<EOF
apiVersion: helm.cattle.io/v1
kind: HelmChartConfig
metadata:
  name: $name
  namespace: $namespace
spec:
  valuesContent: |-
    logs:
      access:
        enabled: "true"
    service:
      spec:
        type: LoadBalancer
    additionalArguments:
    - --entryPoints.websecure.transport.respondingTimeouts.readTimeout=30m
    - --entryPoints.websecure.transport.respondingTimeouts.writeTimeout=30m
EOF

  # 2. Check if the resource exists
  local EXIT_CODE=0
  # Using a global variable to ensure EXIT_CODE is captured correctly under 'set -e'
  rke2_traefik_chart_config_output=$(kubectl get helmchartconfig "${name}" -n "${namespace}" -o yaml 2>&1) || EXIT_CODE=$?

  if [[ $EXIT_CODE -ne 0 ]]; then
    if [[ "$rke2_traefik_chart_config_output" == *"NotFound"* || "$rke2_traefik_chart_config_output" == *"not found"* ]]; then
      echo "Resource '$name' not found. Creating..."
      kubectl apply -f "$manifest"
      return 0
    else
      # Catch critical errors (RBAC, API timeouts, etc.)
      echo "CRITICAL ERROR: kubectl check failed with: $rke2_traefik_chart_config_output EXIT_CODE:$EXIT_CODE"
      return 1
    fi
  fi

  # 3. Print existing resource configuration
  echo "Resource helmchartconfig '${name}' exists:"
  echo "--------------------------------------------------"
  echo "${rke2_traefik_chart_config_output}"
  echo "--------------------------------------------------"

  # Note: Extracting and deep-merging spec.valuesContent (e.g., using yq to preserve custom Helm values)
  # is intentionally skipped. Because valuesContent is an embedded YAML string inside the CRD, a proper merge
  # requires parsing the raw string, performing a key-by-key YAML merge, and re-serializing it back into the spec.
  # Since this patch is designed to initialize the canonical HelmChartConfig manifest matching the v1.9.0 default
  # definition when missing, if the resource already exists, we assume its content is up to date and require no further changes.
}

# rancher_controller_step STEP runs a step that only a ManagedChart controller delivers, unless the
# migration stopped Rancher in an earlier run of this Job, after the step was done. No ManagedChart
# controller runs again before the migration installs Harvester's.
rancher_controller_step() {
  if migration_stopped_rancher; then
    echo "Skip $1: it ran before the migration stopped Rancher"
    return 0
  fi
  "$@"
}

main() {
  wait_repo
  detect_repo
  detect_upgrade
  migrate_rancher_preflight
  migrate_rancher_copy_data
  migrate_rancher_freeze_capi
  pre_upgrade_manifest
  preserve_overcommit_config
  rancher_controller_step pause_all_charts
  rancher_controller_step disable_kubevirt_workload_live_migration
  migrate_longhorn_v1beta1_crds
  upgrade_harvester_cluster_repo
  ensure_ingress_class_name
  apply_extra_nonversion_manifests
  rancher_controller_step upgrade_harvester
  wait_longhorn_upgrade
  reuse_vlan_cn
  rancher_controller_step upgrade_monitoring
  rancher_controller_step upgrade_logging_event_audit
  apply_extra_manifests
  upgrade_addons
  upgrade_harvester_csi_rbac
  # wait fleet bundles upto 90 seconds
  wait_for_fleet_bundles 9
  # ingress will be swapped during the pre drain stage but we can apply traefik default config here
  patch_rke2_traefik_config
  # Every ManagedChart change is done while Rancher's managedchart controller still runs.
  migrate_rancher_cut_over_ui
  migrate_rancher_stop_rancher
  # Harvester's HelmCharts take over only once Rancher is stopped.
  migrate_rancher_adopt_charts
  migrate_rancher_remove_capi
  migrate_rancher_remove_release
}

# Run only when executed, so that tests can source this file.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main
fi
