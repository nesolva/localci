#!/usr/bin/env bash
# Runs every config of specs/MachineState.tla and compares how it ended with specs/expected-machine-state.txt.
#
#   TLA_JAR=<path to tla2tools.jar> scripts/model-machine-state.sh
#
# Also read: TLC_WORKERS (2) and TLC_HEAP (2g). Needs java. TLC runs on copies in a temporary folder, with its usage
# statistics off, so nothing is written to specs/ and nothing goes over the network.
# Exit status: 0 every config ended as its line says, 1 one did not, 2 cannot run.
set -uo pipefail

die() {
	echo "model: $*" >&2
	exit 2
}

specs="$(cd "$(dirname "$0")/.." && pwd)/specs"
expected="$specs/expected-machine-state.txt"
jar="${TLA_JAR-}"
[ -f "$jar" ] || die "set TLA_JAR to the path of tla2tools.jar"
jar="$(cd "$(dirname "$jar")" && pwd)/$(basename "$jar")"
java -version >/dev/null 2>&1 || die "java does not run"
work="$(mktemp -d "${TMPDIR:-/tmp}/model.XXXXXX")" || die "cannot make a temporary folder"
trap 'rm -rf "$work"' EXIT
cp "$specs"/MachineState*.tla "$specs"/MachineState*.cfg "$work"/ || die "cannot copy the models"

# TLC names a violated invariant or action property; for a liveness property it does not, so such a config must list
# only one property and the line says which.
verdict() { # <log> <config file> <TLC exit status>
	local name
	case "$3" in
	0) grep -q '^Model checking completed\. No error has been found\.' "$1" && { echo pass; return; } ;;
	12) name="$(sed -n 's/^Error: Invariant \([A-Za-z0-9_]*\) is violated.*/\1/p' "$1" | head -n 1)" ;;
	13)
		name="$(sed -n 's/^Error: Action property \([A-Za-z0-9_]*\) is violated.*/\1/p' "$1" | head -n 1)"
		if [ -z "$name" ] && grep -q '^Error: Temporal properties were violated\.' "$1"; then
			name="$(awk '/^PROPERT/ {on=1; next} /^[A-Z]/ {on=0} on {print $1}' "$2")"
			case "$name" in *$'\n'*) name= ;; esac
		fi
		;;
	esac
	[ -n "${name-}" ] && { echo "fail:$name"; return; }
	echo "no verdict (TLC exit $3)"
}

bad=0
total=0
while read -r config module want rest || [ -n "$config" ]; do
	case "$config" in '' | '#'*) continue ;; esac
	[ -z "$rest" ] || die "bad line in $expected: $config $module $want $rest"
	total=$((total + 1))
	(cd "$work" && java "-Xmx${TLC_HEAP:-2g}" -XX:+UseParallelGC "-Djava.io.tmpdir=$work" \
		-Dutil.ExecutionStatisticsCollector.id=NO_STATISTICS -cp "$jar" tlc2.TLC -workers "${TLC_WORKERS:-2}" \
		-metadir "$work/states" -config "$config.cfg" "$module.tla") >"$work/$config.log" 2>&1
	got="$(verdict "$work/$config.log" "$work/$config.cfg" "$?")"
	rm -rf "$work/states"
	if [ "$got" = "$want" ]; then
		printf '%-40s %-24s as expected\n' "$config" "$want"
	else
		bad=$((bad + 1))
		printf '%-40s %-24s MISMATCH, got %s\n' "$config" "$want" "$got"
	fi
done <"$expected"
[ "$total" -gt 0 ] || die "no config in $expected"
[ "$bad" -eq 0 ] || { echo "model: $bad of $total did not end as expected"; exit 1; }
echo "model: $total of $total as expected"
