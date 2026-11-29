#!/usr/bin/env bash
# Record a cluster baseline for diff.sh. See usage().
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib.sh
. "$HERE/lib.sh"

POD_NAMESPACES="kube-system harvester-system longhorn-system cattle-fleet-system cattle-fleet-local-system"
ETCD_ENDPOINT=https://127.0.0.1:2379
# CA, client cert and client key for etcdctl, tried in order: RKE2, then kubeadm.
ETCD_CERT_SETS='
/var/lib/rancher/rke2/server/tls/etcd/server-ca.crt /var/lib/rancher/rke2/server/tls/etcd/server-client.crt /var/lib/rancher/rke2/server/tls/etcd/server-client.key
/etc/kubernetes/pki/etcd/ca.crt /etc/kubernetes/pki/etcd/healthcheck-client.crt /etc/kubernetes/pki/etcd/healthcheck-client.key
'
RKE2_PROBE='
for u in rke2-server rke2-agent; do
	if systemctl is-active --quiet "$u"; then
		echo "$u=$(systemctl show -p ActiveEnterTimestamp --value "$u")"
	fi
done
echo probe=ok
'

usage() {
	cat <<EOF
Usage: $RF_PROG [options] OUTPUT
       $RF_PROG [options] -o OUTPUT

Record a baseline that diff.sh compares: node UIDs, etcd member IDs, helm release
revisions, pod UIDs and restarts in $POD_NAMESPACES,
VMI UIDs and phases, and when each node's rke2-server or rke2-agent last started.
OUTPUT gets one sorted "key<TAB>value" line per fact, after '#' header lines.

Options:
  -o, --output FILE    write the snapshot to FILE
  -h, --help           show this help

$RF_COMMON_USAGE

Take the before and after snapshots with the same --ssh-hosts: rke2 keys name the host.
Exit status: 0 written, 2 usage or tool errors.
EOF
}

OUT=
while [ $# -gt 0 ]; do
	case "$1" in --*=*) set -- "${1%%=*}" "${1#*=}" "${@:2}" ;; esac
	rf_common_opt "$@"
	if [ "$RF_SHIFT" -gt 0 ]; then
		shift "$RF_SHIFT"
		continue
	fi
	case "$1" in
	-o | --output) rf_need_val "$@"; [ -z "$OUT" ] || rf_usage_error "output given twice"; OUT=$2; shift 2 ;;
	-h | --help) usage; exit 0 ;;
	-*) rf_usage_error "unknown option: $1" ;;
	*) [ -z "$OUT" ] || rf_usage_error "output given twice"; OUT=$1; shift ;;
	esac
done
[ -n "$OUT" ] || rf_usage_error "no output file given"

rf_require_tools kubectl jq
rf_init_tmp
D=$RF_TMP

snap_nodes() {
	rf_kget "$D/nodes.json" nodes
	jq -r '.items[] | "node/\(.metadata.name)/uid\t\(.metadata.uid)"' "$D/nodes.json"
}

snap_etcd() {
	local pod ca cert key list
	rf_kget "$D/etcd-pods.json" pods -n kube-system -l component=etcd --field-selector=status.phase=Running
	pod=$(jq -r '[.items[].metadata.name] | sort | .[0] // empty' "$D/etcd-pods.json")
	if [ -z "$pod" ]; then
		rf_warn "no Running pod with label component=etcd in kube-system; no etcd lines"
		return 0
	fi
	while read -r ca cert key; do
		[ -n "$ca" ] || continue
		if list=$(kc exec -n kube-system "$pod" -- etcdctl --endpoints="$ETCD_ENDPOINT" \
			--cacert="$ca" --cert="$cert" --key="$key" member list </dev/null 2>>"$D/etcd.err"); then
			# Simple output: "ID, STATUS, NAME, PEER URLS, CLIENT URLS, IS LEARNER".
			printf '%s\n' "$list" | awk -F ', ' 'NF >= 3 {
				print "etcd/" ($3 == "" ? "unstarted-" $1 : $3) "/id\t" $1 }'
			return 0
		fi
	done <<EOF
$ETCD_CERT_SETS
EOF
	rf_warn "etcdctl member list failed in kube-system/$pod with the RKE2 and kubeadm certs; no etcd lines"
	sed 's/^/  /' "$D/etcd.err" >&2
}

snap_helm() {
	if ! command -v helm >/dev/null 2>&1; then
		rf_warn "helm not found; no helm lines"
		return 0
	fi
	local args=(list -A --max 100000 -o json)
	if [ -n "$RF_CONTEXT" ]; then args+=(--kube-context "$RF_CONTEXT"); fi
	# helm 3 lists every status only with -a; helm 4 always does and has no -a.
	case "$(helm version --template '{{.Version}}' 2>/dev/null)" in v3.*) args+=(-a) ;; esac
	helm "${args[@]}" >"$D/helm.json" 2>"$D/helm.err" ||
		{ cat "$D/helm.err" >&2; rf_die "helm list failed"; }
	jq -r '.[] | "helm/\(.namespace)/\(.name)\trevision=\(.revision) status=\(.status)"' "$D/helm.json"
}

snap_pods() {
	rf_kget "$D/pods.json" pods -A
	jq -r --arg ns "$POD_NAMESPACES" '($ns | split(" ")) as $want
		| .items[] | select(.metadata.namespace | IN($want[]))
		| "pod/\(.metadata.namespace)/\(.metadata.name)" as $k
		| "\($k)/uid\t\(.metadata.uid)",
		  "\($k)/restarts\t\([.status.containerStatuses[]?.restartCount] | add // 0)"' "$D/pods.json"
}

snap_vmis() {
	rf_kget "$D/vmi-crd.json" crd virtualmachineinstances.kubevirt.io --ignore-not-found
	if [ ! -s "$D/vmi-crd.json" ]; then
		echo "note: no virtualmachineinstances.kubevirt.io resource; no vmi lines" >&2
		return 0
	fi
	rf_kget "$D/vmis.json" virtualmachineinstances.kubevirt.io -A
	jq -r '.items[] | "vmi/\(.metadata.namespace)/\(.metadata.name)" as $k
		| "\($k)/uid\t\(.metadata.uid)", "\($k)/phase\t\(.status.phase // "")"' "$D/vmis.json"
}

snap_rke2() {
	if [ -n "$RF_SKIP_NODE_CHECKS" ]; then
		echo "note: --skip-node-checks; no rke2 lines" >&2
		return 0
	fi
	rf_probe_hosts "$RKE2_PROBE" "$D/rke2.tsv" || rf_die "cannot list the node hosts"
	awk -F '\t' '$2 == "probe-error" { print "warning: host " $1 " probe failed (" $3 "); no rke2 lines" }' \
		"$D/rke2.tsv" >&2
	awk -F '\t' '$2 ~ /^rke2-(server|agent)$/ { print "rke2/" $1 "/" $2 "/active-enter\t" $3 }' "$D/rke2.tsv"
}

# Each section runs in this shell, so rf_die exits the script.
BODY="$D/body"
: >"$BODY"
for section in snap_nodes snap_etcd snap_helm snap_pods snap_vmis snap_rke2; do
	"$section" >>"$BODY"
done

ctx=${RF_CONTEXT:-$(kc config current-context 2>/dev/null || echo unknown)}
tmp_out="$OUT.tmp.$$"
{
	echo "# rancher-free snapshot"
	echo "# time: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
	echo "# context: $ctx"
	LC_ALL=C sort -u "$BODY"
} >"$tmp_out"
mv "$tmp_out" "$OUT"
echo "wrote $(LC_ALL=C grep -vc '^#' "$OUT") lines to $OUT" >&2
