# Shared helpers for invariants.sh, snapshot.sh and diff.sh. Source it, do not run it.
# Portable to macOS /bin/bash 3.2: no associative arrays, mapfile or ${var,,}.

RF_PROG=${0##*/}
RF_CONTEXT=
RF_SSH_HOSTS=
RF_SSH_USER=
RF_SKIP_NODE_CHECKS=
RF_SUDO=${RF_SUDO-sudo -n}
RF_SSH_OPTS=${RF_SSH_OPTS-}
RF_TMP=

rf_warn() { printf 'warning: %s\n' "$*" >&2; }
rf_die() { printf '%s: error: %s\n' "$RF_PROG" "$*" >&2; exit 2; }
rf_usage_error() {
	printf '%s: %s\nRun %s --help for usage.\n' "$RF_PROG" "$*" "$RF_PROG" >&2
	exit 2
}

rf_need_val() { [ $# -ge 2 ] || rf_usage_error "$1 needs a value"; }

# rf_common_opt ARGS...: consume one cluster or node-access option from the front of ARGS.
# Sets RF_SHIFT to the number of words consumed, 0 when $1 is not one of these options.
rf_common_opt() {
	RF_SHIFT=2
	case "$1" in
	--context) rf_need_val "$@"; RF_CONTEXT=$2 ;;
	--kubeconfig) rf_need_val "$@"; export KUBECONFIG="$2" ;;
	--ssh-hosts) rf_need_val "$@"; RF_SSH_HOSTS=$2 ;;
	--ssh-user) rf_need_val "$@"; RF_SSH_USER=$2 ;;
	--skip-node-checks) RF_SKIP_NODE_CHECKS=1; RF_SHIFT=1 ;;
	*) RF_SHIFT=0 ;;
	esac
}

RF_COMMON_USAGE='Cluster access (kubectl and helm honor KUBECONFIG):
  --kubeconfig FILE    use FILE instead of $KUBECONFIG
  --context NAME       kubeconfig context to use

Node access (SSH, needed for the node checks):
  --ssh-hosts "H1,H2"  node hosts, comma or space separated (default: every Node InternalIP)
  --ssh-user USER      SSH user (default: whatever ssh config decides)
  --skip-node-checks   do not SSH to the nodes
  RF_SSH_OPTS          extra ssh options, split on whitespace
                       (e.g. "-i key -o StrictHostKeyChecking=accept-new")
  RF_SUDO              prefix for remote commands (default "sudo -n", empty to disable)'

rf_require_tools() {
	local t missing=
	for t in "$@"; do
		command -v "$t" >/dev/null 2>&1 || missing="$missing $t"
	done
	[ -z "$missing" ] || rf_die "missing required tool(s):$missing"
}

rf_init_tmp() {
	RF_TMP=$(mktemp -d "${TMPDIR:-/tmp}/rancher-free.XXXXXX") || rf_die "cannot create a temp dir"
	trap 'rm -rf "$RF_TMP"' EXIT
}

kc() {
	if [ -n "$RF_CONTEXT" ]; then
		kubectl --context "$RF_CONTEXT" "$@"
	else
		kubectl "$@"
	fi
}

# rf_kget FILE ARGS...: write "kubectl get ARGS -o json" to FILE. Exits 2 when kubectl fails.
# With --ignore-not-found and a named object, a missing object leaves FILE empty.
rf_kget() {
	local out=$1
	shift
	if ! kc get "$@" -o json >"$out" 2>"$out.err"; then
		cat "$out.err" >&2
		rf_die "kubectl get $* failed"
	fi
}

# rf_read_list FILE: print FILE's entries, without '#' comments, blank lines and edge whitespace.
rf_read_list() {
	sed -e 's/#.*//' -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e '/^$/d' "$1"
}

# rf_glob_tag GLOBS: GLOBS holds shell globs, one per line. For each TAB-separated line on
# stdin, print "Y<TAB>line" when field 1 matches any glob, else "N<TAB>line".
# '*' and '?' match any character, including '/', as in a bash case pattern.
rf_glob_tag() {
	RF_GLOBS=$1 LC_ALL=C awk -F '\t' '
	function glob2re(g,   re, i, j, n, c, cls) {
		re = "^"; n = length(g)
		for (i = 1; i <= n; i++) {
			c = substr(g, i, 1)
			if (c == "*") re = re ".*"
			else if (c == "?") re = re "."
			else if (c == "[" && (j = index(substr(g, i + 1), "]")) > 1) {
				cls = substr(g, i + 1, j - 1)
				if (substr(cls, 1, 1) == "!") cls = "^" substr(cls, 2)
				re = re "[" cls "]"; i += j
			}
			else if (index("\\.^$+(){}|[]", c)) re = re "\\" c
			else re = re c
		}
		return re "$"
	}
	BEGIN {
		m = split(ENVIRON["RF_GLOBS"], raw, "\n")
		for (i = 1; i <= m; i++) {
			g = raw[i]; gsub(/^[ \t]+|[ \t]+$/, "", g)
			if (g != "") re[n++] = glob2re(g)
		}
	}
	{
		hit = "N"
		for (i = 0; i < n; i++) if ($1 ~ re[i]) { hit = "Y"; break }
		print hit "\t" $0
	}'
}

# rf_forbidden RULES: stdin lines "<fact><TAB><object>". Prints "<object> [<fact>, ...]" once per
# object that has a fact matching a glob in RULES (one per line), listing the matching facts.
rf_forbidden() {
	LC_ALL=C sort -u | rf_glob_tag "$1" | LC_ALL=C awk -F '\t' '
	# Test membership before assigning: mawk creates f[o] before evaluating the right side.
	$1 == "Y" { if ($3 in f) f[$3] = f[$3] ", " $2; else f[$3] = $2 }
	END { for (o in f) print o " [" f[o] "]" }' | LC_ALL=C sort
}

# rf_ssh_hosts: print the node hosts, one per line: --ssh-hosts, else each Node's InternalIP
# (its name when it has none).
rf_ssh_hosts() {
	if [ -n "$RF_SSH_HOSTS" ]; then
		printf '%s\n' "$RF_SSH_HOSTS" | tr ', ' '\n\n' | sed '/^$/d'
		return
	fi
	kc get nodes -o json | jq -r '.items[]
		| ([.status.addresses[]? | select(.type == "InternalIP") | .address][0] // .metadata.name)'
}

# rf_ssh_script HOST FILE: run the sh script FILE on HOST, as root through RF_SUDO.
rf_ssh_script() {
	local target=$1
	if [ -n "$RF_SSH_USER" ]; then
		target="$RF_SSH_USER@$1"
	fi
	# RF_SSH_OPTS is split on whitespace on purpose.
	# shellcheck disable=SC2086
	ssh -o BatchMode=yes -o ConnectTimeout=10 $RF_SSH_OPTS "$target" "$RF_SUDO sh -s" <"$2"
}

# rf_probe_hosts SCRIPT OUT: run SCRIPT (sh source that prints key=value lines and ends with
# "echo probe=ok") on every node host. Writes TAB-separated "host key value" lines to OUT: one
# "host probe ok" plus one line per key=value for each host that finished, and
# "host probe-error reason" for each host that did not.
rf_probe_hosts() {
	local script="$RF_TMP/probe.sh" out=$2 hosts host res rc reason
	printf '%s\n' "$1" >"$script"
	: >"$out"
	hosts=$(rf_ssh_hosts) || return 1
	for host in $hosts; do
		rc=0
		res=$(rf_ssh_script "$host" "$script" 2>"$RF_TMP/ssh.err") || rc=$?
		if printf '%s\n' "$res" | grep -qx 'probe=ok'; then
			printf '%s\n' "$res" | awk -v h="$host" '
				BEGIN { print h "\tprobe\tok" }
				(i = index($0, "=")) > 1 && substr($0, 1, i - 1) != "probe" {
					print h "\t" substr($0, 1, i - 1) "\t" substr($0, i + 1)
				}' >>"$out"
		else
			reason=$(sed '/^[[:space:]]*$/d' "$RF_TMP/ssh.err" | tail -n 1)
			printf '%s\tprobe-error\tssh exit %s: %s\n' "$host" "$rc" "${reason:-no output}" >>"$out"
		fi
	done
}
