#!/usr/bin/env bash
# Compare two snapshot.sh files. See usage().
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib.sh
. "$HERE/lib.sh"

usage() {
	cat <<EOF
Usage: $RF_PROG [--allow FILE] BEFORE AFTER

Compare two snapshot.sh files key by key and print, sorted by key:
  changed KEY: OLD -> NEW
  removed KEY: OLD
  added KEY: NEW
'#' header lines are ignored.

Options:
  --allow FILE   shell globs over keys, one per line ('#' comments), for differences that
                 are expected, e.g. "pod/kube-system/*/restarts" or "helm/*". Matching
                 differences are listed under "allowed:" and do not fail.
  -h, --help     show this help

Exit status: 0 no differences outside --allow, 1 otherwise, 2 usage errors.
EOF
}

ALLOW=
FILES=
NFILES=0
while [ $# -gt 0 ]; do
	case "$1" in --*=*) set -- "${1%%=*}" "${1#*=}" "${@:2}" ;; esac
	case "$1" in
	--allow) rf_need_val "$@"; ALLOW=$2; shift 2 ;;
	-h | --help) usage; exit 0 ;;
	-*) rf_usage_error "unknown option: $1" ;;
	*)
		NFILES=$((NFILES + 1))
		if [ "$NFILES" -eq 1 ]; then BEFORE=$1; else AFTER=$1; fi
		shift
		;;
	esac
done
[ "$NFILES" -eq 2 ] || rf_usage_error "want BEFORE and AFTER files, got $NFILES"
for f in "$BEFORE" "$AFTER" ${ALLOW:+"$ALLOW"}; do
	[ -r "$f" ] || rf_die "cannot read $f"
done
GLOBS=
if [ -n "$ALLOW" ]; then GLOBS=$(rf_read_list "$ALLOW"); fi
rf_init_tmp
TAGGED="$RF_TMP/tagged"

# One pass over each file with a hash of BEFORE, then a sort: O(n log n).
# Report lines are "key<TAB>text" so rf_glob_tag matches the key.
LC_ALL=C awk -F '\t' -v before="$BEFORE" '
	function val(line) { return substr(line, index(line, "\t") + 1) }
	BEGIN {
		while ((getline line < before) > 0) {
			if (line ~ /^#/ || line == "") continue
			k = line; sub(/\t.*/, "", k); b[k] = val(line)
		}
	}
	/^#/ || $0 == "" { next }
	{
		k = $1; v = val($0); seen[k] = 1
		if (!(k in b)) print k "\tadded " k ": " v
		else if (b[k] != v) print k "\tchanged " k ": " b[k] " -> " v
	}
	END { for (k in b) if (!(k in seen)) print k "\tremoved " k ": " b[k] }
' "$AFTER" | LC_ALL=C sort | rf_glob_tag "$GLOBS" >"$TAGGED"

denied=$(awk -F '\t' '$1 == "N"' "$TAGGED" | wc -l | tr -d ' ')
allowed=$(awk -F '\t' '$1 == "Y"' "$TAGGED" | wc -l | tr -d ' ')
awk -F '\t' '$1 == "N" { print substr($0, length($1 $2) + 3) }' "$TAGGED"
if [ "$allowed" -gt 0 ]; then
	echo "allowed:"
	awk -F '\t' '$1 == "Y" { print "  " substr($0, length($1 $2) + 3) }' "$TAGGED"
fi
echo "$denied difference(s) not allowed, $allowed allowed"
if [ "$denied" -gt 0 ]; then exit 1; fi
exit 0
