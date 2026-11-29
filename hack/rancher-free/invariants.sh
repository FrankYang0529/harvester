#!/usr/bin/env bash
# Check a Harvester cluster for the Rancher-free target state. See usage().
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib.sh
. "$HERE/lib.sh"

CRDS_FILE="$HERE/allowed-crds.txt"
CHARTS_FILE="$HERE/harvester-helmcharts.txt"

# Objects that must not exist. Each rule is a shell glob over one "<field>:<value>" fact of an
# object; an object with any matching fact is a violation.
POD_RULES='
label:app=rancher
label:app=rancher-webhook
ns:cattle-turtles-system
ns:cattle-capi-system
ns:cattle-provisioning-capi-system
name:helm-operation-*
'
WEBHOOK_RULES='
name:rancher.cattle.io
name:capi-*
'
APISERVICE_RULES='
name:v1.ext.cattle.io
'
NODE_RULES='
annotation:etcd.rke2.cattle.io/remove
finalizer:wrangler.cattle.io/node-remove-controller
'
# A CRD in one of these API groups must match an entry in allowed-crds.txt.
CRD_GROUPS='
cattle.io
*.cattle.io
cluster.x-k8s.io
*.cluster.x-k8s.io
'
# Every HelmChart in harvester-helmcharts.txt must have these spec fields.
HELMCHART_SPEC='{"failurePolicy":"retry","forceConflicts":true}'
TOKEN_SECRET=harvester-system/harvester-cluster-token
VIP_CONFIGMAP=harvester-system/vip
API_PATH=/v1/harvester/kubevirt.io.virtualmachines

# Runs on every node host as root. The process scan reads /proc/*/exe, so it never matches
# this script's own command line.
NODE_PROBE='
u=rancher-system-agent
echo "agent_load=$(systemctl show -p LoadState --value "$u.service" 2>/dev/null)"
echo "agent_active=$(systemctl show -p ActiveState --value "$u.service" 2>/dev/null)"
for d in /etc/systemd/system /usr/lib/systemd/system /lib/systemd/system /run/systemd/system; do
	if [ -e "$d/$u.service" ]; then echo "agent_unit_file=$d/$u.service"; fi
done
for p in /proc/[0-9]*; do
	e=$(readlink "$p/exe" 2>/dev/null) || continue
	case "${e##*/}" in "$u" | "$u (deleted)") echo "agent_pid=${p#/proc/}" ;; esac
done
if [ -e /etc/rancher/agent ]; then echo etc_rancher_agent=present; fi
if [ -d /var/lib/rancher/agent/images ]; then echo agent_images=present; fi
ca=/var/lib/rancher/rke2/server/tls/server-ca.crt
if [ -e "$ca" ]; then echo "server_ca_sha256=$(sha256sum "$ca" | cut -d" " -f1)"; fi
echo probe=ok
'

usage() {
	cat <<EOF
Usage: $RF_PROG [options]

Check a Harvester cluster for the Rancher-free target state: no embedded Rancher,
rancher-webhook, turtles, CAPI or rancher-system-agent; fleet, the ManagedChart
controller and SUC deployed by Harvester-owned HelmCharts; API auth and the cluster
token intact. Prints every check, then every violation.

Options:
  --vip HOST[:PORT]    Harvester VIP for the API auth check
                       (default: key "ip" of ConfigMap $VIP_CONFIGMAP)
  -h, --help           show this help

$RF_COMMON_USAGE

Data files next to this script:
  allowed-crds.txt          CRD names or globs allowed in *.cattle.io / *.cluster.x-k8s.io
  harvester-helmcharts.txt  namespace/name of each Harvester-owned HelmChart

Exit status: 0 no violations, 1 violations, 2 usage, tool or check errors.
EOF
}

VIP=
while [ $# -gt 0 ]; do
	case "$1" in --*=*) set -- "${1%%=*}" "${1#*=}" "${@:2}" ;; esac
	rf_common_opt "$@"
	if [ "$RF_SHIFT" -gt 0 ]; then
		shift "$RF_SHIFT"
		continue
	fi
	case "$1" in
	--vip) rf_need_val "$@"; VIP=$2; shift 2 ;;
	-h | --help) usage; exit 0 ;;
	*) rf_usage_error "unknown argument: $1" ;;
	esac
done

rf_require_tools kubectl jq curl
[ -r "$CRDS_FILE" ] || rf_die "cannot read $CRDS_FILE"
[ -r "$CHARTS_FILE" ] || rf_die "cannot read $CHARTS_FILE"
bad=$(rf_read_list "$CHARTS_FILE" | grep -v '^[^/[:space:]]\{1,\}/[^/[:space:]]\{1,\}$' || true)
[ -z "$bad" ] || rf_die "$CHARTS_FILE: want namespace/name, got: $bad"
rf_init_tmp

# Fetch everything once; the checks below only read these files.
D=$RF_TMP
rf_kget "$D/nodes.json" nodes
rf_kget "$D/pods.json" pods -A
rf_kget "$D/vwc.json" validatingwebhookconfigurations
rf_kget "$D/mwc.json" mutatingwebhookconfigurations
rf_kget "$D/apiservices.json" apiservices
rf_kget "$D/crds.json" customresourcedefinitions
rf_kget "$D/secret.json" secret -n "${TOKEN_SECRET%%/*}" "${TOKEN_SECRET#*/}" --ignore-not-found
rf_kget "$D/vip.json" configmap -n "${VIP_CONFIGMAP%%/*}" "${VIP_CONFIGMAP#*/}" --ignore-not-found
HAVE_HC_CRD=$(jq -r '.items[] | select(.metadata.name == "helmcharts.helm.cattle.io") | "yes"' "$D/crds.json")
if [ -n "$HAVE_HC_CRD" ]; then
	rf_kget "$D/helmcharts.json" helmcharts.helm.cattle.io -A
else
	echo '{"items":[]}' >"$D/helmcharts.json"
fi

VIP_SOURCE="--vip"
if [ -z "$VIP" ] && [ -s "$D/vip.json" ]; then
	VIP=$(jq -r '.data.ip // empty' "$D/vip.json")
	VIP_SOURCE="ConfigMap $VIP_CONFIGMAP"
fi
# The server CA hash that the full cluster token pins, empty without a well-formed fullToken.
CA_HASH=
if [ -s "$D/secret.json" ]; then
	CA_HASH=$(jq -r '.data.fullToken // empty | @base64d
		| capture("^K10(?<h>[0-9a-f]{64})::") | .h' "$D/secret.json" 2>/dev/null || true)
fi

FACTS="$D/node-facts.tsv"
if [ -z "$RF_SKIP_NODE_CHECKS" ]; then
	rf_probe_hosts "$NODE_PROBE" "$FACTS" || rf_die "cannot list the node hosts"
fi

# --- checks: each prints one violation per line and nothing else on stdout ---

check_pods() {
	jq -r '.items[] | .metadata as $m | "pod \($m.namespace)/\($m.name)" as $o
		| ("name:" + $m.name), ("ns:" + $m.namespace),
		  (($m.labels // {}) | to_entries[] | "label:\(.key)=\(.value)")
		| . + "\t" + $o' "$D/pods.json" | rf_forbidden "$POD_RULES"
}

check_webhooks() {
	{
		jq -r '.items[] | "name:\(.metadata.name)\tValidatingWebhookConfiguration \(.metadata.name)"' "$D/vwc.json"
		jq -r '.items[] | "name:\(.metadata.name)\tMutatingWebhookConfiguration \(.metadata.name)"' "$D/mwc.json"
	} | rf_forbidden "$WEBHOOK_RULES"
}

check_apiservice_gone() {
	jq -r '.items[] | "name:\(.metadata.name)\tAPIService \(.metadata.name)"' "$D/apiservices.json" |
		rf_forbidden "$APISERVICE_RULES"
}

check_apiservices_available() {
	jq -r '.items[] | ([.status.conditions[]? | select(.type == "Available")][0]) as $c
		| select(($c.status // "") != "True")
		| "APIService \(.metadata.name): Available=\($c.status // "missing")"
		  + (if $c.reason then " (\($c.reason))" else "" end)' "$D/apiservices.json"
}

check_crds() {
	jq -r '.items[] | "\(.spec.group)\t\(.metadata.name)"' "$D/crds.json" |
		rf_glob_tag "$CRD_GROUPS" | awk -F '\t' '$1 == "Y" { print $3 "\t" $2 }' |
		rf_glob_tag "$(rf_read_list "$CRDS_FILE")" |
		awk -F '\t' '$1 == "N" { print "CRD " $2 " (group " $3 ") is not in allowed-crds.txt" }'
}

check_node_markers() {
	jq -r '.items[] | "node \(.metadata.name)" as $o
		| ((.metadata.annotations // {}) | keys[] | "annotation:" + .),
		  ((.metadata.finalizers // [])[] | "finalizer:" + .)
		| . + "\t" + $o' "$D/nodes.json" | rf_forbidden "$NODE_RULES"
}

check_node_ssh() {
	awk -F '\t' '$2 == "probe-error" { print "host " $1 ": probe failed (" $3 ")" }' "$FACTS"
}

check_system_agent() {
	awk -F '\t' '
	$2 == "probe" { h[$1] = 1 }
	$2 == "agent_load" { load[$1] = $3 }
	$2 == "agent_active" { act[$1] = $3 }
	$2 == "agent_unit_file" { if ($1 in uf) uf[$1] = uf[$1] " " $3; else uf[$1] = $3 }
	$2 == "agent_pid" { if ($1 in pid) pid[$1] = pid[$1] " " $3; else pid[$1] = $3 }
	$2 == "etc_rancher_agent" { etc[$1] = 1 }
	END {
		for (x in h) {
			if ((load[x] != "" && load[x] != "not-found") || (x in uf) ||
			    act[x] ~ /^(active|activating|reloading|deactivating)$/)
				print "host " x ": rancher-system-agent unit present (LoadState=" load[x] \
				      " ActiveState=" act[x] ((x in uf) ? " files: " uf[x] : "") ")"
			if (x in pid) print "host " x ": rancher-system-agent process running (pid " pid[x] ")"
			if (x in etc) print "host " x ": /etc/rancher/agent exists"
		}
	}' "$FACTS"
}

check_helmcharts() {
	rf_read_list "$CHARTS_FILE" |
		jq -R -r --slurpfile hc "$D/helmcharts.json" --argjson want "$HELMCHART_SPEC" \
			--arg crd "$HAVE_HC_CRD" '
		. as $id
		| ([$hc[0].items[] | select("\(.metadata.namespace)/\(.metadata.name)" == $id)][0]) as $c
		| if $c == null then
			"HelmChart \($id): missing" + (if $crd == "" then " (CRD helmcharts.helm.cattle.io not installed)" else "" end)
		  else
			($c.spec // {}) as $s
			| [$want | to_entries[] | .key as $k | .value as $v | select($s[$k] != $v)
			   | "spec.\($k)=\(if $s | has($k) then $s[$k] | tojson else "unset" end), want \($v | tojson)"]
			| select(length > 0) | "HelmChart \($id): " + join("; ")
		  end'
}

check_api_auth() {
	if [ -z "$VIP" ]; then
		echo "VIP unknown, API auth not checked (pass --vip or create ConfigMap $VIP_CONFIGMAP)"
		return 0
	fi
	local url="https://$VIP$API_PATH" code rc label hdr
	for label in "anonymous GET" "GET with Impersonate-User: admin and no token"; do
		hdr=()
		case "$label" in *Impersonate*) hdr=(-H "Impersonate-User: admin") ;; esac
		rc=0
		code=$(curl -k -s -o /dev/null -w '%{http_code}' --max-time 10 ${hdr[@]+"${hdr[@]}"} "$url") || rc=$?
		if [ "$code" != 401 ]; then
			echo "$label $url: HTTP $code, want 401$([ "$rc" -eq 0 ] || echo " (curl exit $rc)")"
		fi
	done
}

check_cluster_token() {
	if [ ! -s "$D/secret.json" ]; then
		echo "Secret $TOKEN_SECRET missing"
		return 0
	fi
	# Never print the token values.
	jq -r --arg s "$TOKEN_SECRET" '
		(.data.token // "" | @base64d) as $t
		| (if $t == "" then "data.token missing or empty" else empty end),
		  (if .data.fullToken then
			(.data.fullToken | @base64d) as $f
			| (if $f | test("^K10[0-9a-f]{64}::") then empty
			   else "data.fullToken does not start with K10<sha256 hex>::" end),
			  (if $t == "" or ($f | endswith("::server:" + $t)) then empty
			   else "data.fullToken does not end in ::server:<data.token>" end)
		   else empty end)
		| "Secret \($s): " + .' "$D/secret.json"
}

check_node_paths() {
	awk -F '\t' -v want="$CA_HASH" '
	$2 == "probe" { h[$1] = 1 }
	$2 == "agent_images" { img[$1] = 1 }
	$2 == "server_ca_sha256" { ca[$1] = $3 }
	END {
		for (x in h) {
			if (!(x in img)) print "host " x ": /var/lib/rancher/agent/images missing"
			if (want != "" && (x in ca) && ca[x] != want)
				print "host " x ": sha256 of server-ca.crt is " ca[x] ", fullToken pins " want
		}
	}' "$FACTS"
}

# --- runner ---

if [ -t 1 ]; then
	C_PASS=$'\033[32m' C_FAIL=$'\033[31m' C_SKIP=$'\033[33m' C_OFF=$'\033[0m'
else
	C_PASS= C_FAIL= C_SKIP= C_OFF=
fi
VIOLATIONS="$D/violations"
: >"$VIOLATIONS"
ERRORS=0

status_line() { # STATUS COLOR ID TITLE
	printf '%s%-5s%s %-21s %s\n' "$2" "$1" "$C_OFF" "$3" "$4"
}

# run_check ID TITLE FUNC: run FUNC, print PASS or FAIL with its violations, and record them.
run_check() {
	local id=$1 title=$2 fn=$3 out rc=0
	out=$("$fn" 2>"$D/check.err") || rc=$?
	if [ "$rc" -ne 0 ]; then
		ERRORS=$((ERRORS + 1))
		status_line ERROR "$C_FAIL" "$id" "$title"
		sed 's/^/      /' "$D/check.err"
		return 0
	fi
	out=$(printf '%s\n' "$out" | sed '/^$/d' | LC_ALL=C sort -u)
	if [ -z "$out" ]; then
		status_line PASS "$C_PASS" "$id" "$title"
		return 0
	fi
	status_line FAIL "$C_FAIL" "$id" "$title"
	printf '%s\n' "$out" | sed 's/^/      /'
	printf '%s\n' "$out" | sed "s/^/$id: /" >>"$VIOLATIONS"
}

# node_check ID TITLE FUNC: run_check, or SKIP under --skip-node-checks.
node_check() {
	if [ -n "$RF_SKIP_NODE_CHECKS" ]; then
		status_line SKIP "$C_SKIP" "$1" "$2 (--skip-node-checks)"
	else
		run_check "$@"
	fi
}

spec_desc=$(jq -r 'to_entries | map("\(.key)=\(.value)") | join(", ")' <<<"$HELMCHART_SPEC")

run_check pods "no rancher, rancher-webhook, turtles, CAPI or helm-operation pods" check_pods
run_check webhooks "no rancher.cattle.io or capi-* webhook configurations" check_webhooks
run_check apiservice-ext "APIService v1.ext.cattle.io is gone" check_apiservice_gone
run_check apiservices "every APIService is Available" check_apiservices_available
run_check crds "every cattle.io / cluster.x-k8s.io CRD is in allowed-crds.txt" check_crds
run_check node-markers "no node removal annotation or finalizer" check_node_markers
node_check node-ssh "every node host runs the probe over SSH" check_node_ssh
node_check system-agent "no rancher-system-agent unit, process or /etc/rancher/agent" check_system_agent
run_check helmcharts "harvester-helmcharts.txt HelmCharts exist with $spec_desc" check_helmcharts
run_check api-auth "https://${VIP:-<VIP>}$API_PATH answers 401 without a token${VIP:+ (VIP from $VIP_SOURCE)}" check_api_auth
run_check cluster-token "Secret $TOKEN_SECRET has data.token, fullToken matches" check_cluster_token
node_check node-paths "/var/lib/rancher/agent/images exists, server-ca.crt matches fullToken" check_node_paths

n=$(sed -n '$=' "$VIOLATIONS")
n=${n:-0}
echo
echo "$n violation(s)$([ "$ERRORS" -eq 0 ] || echo ", $ERRORS check(s) failed to run")"
sed 's/^/  /' "$VIOLATIONS"
if [ "$ERRORS" -gt 0 ]; then exit 2; fi
if [ "$n" -gt 0 ]; then exit 1; fi
exit 0
