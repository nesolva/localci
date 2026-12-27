#!/usr/bin/env bash
# Model-checks the TLA+ models in specs/ against specs/expected.txt.
#
#   TLA_JAR=<path to tla2tools.jar> scripts/model.sh [--all]
#
# Without --all only the `quick` lines run. Also read: TLC_WORKERS (2), TLC_HEAP (2g) and MODEL_EXPECTED (another
# expectations file; the models and configs still come from specs/). Needs java. Never touches the network.
# Exit status: 0 every model ended as its line says, 1 one of them did not, 2 cannot run.
set -uo pipefail

die() {
	echo "model: $*" >&2
	exit 2
}

all=0
case "$#:${1-}" in
0:) ;;
1:--all) all=1 ;;
*) die "usage: scripts/model.sh [--all]" ;;
esac

specs="$(cd "$(dirname "$0")/.." && pwd)/specs"
expected="${MODEL_EXPECTED:-$specs/expected.txt}"
workers="${TLC_WORKERS:-2}"
heap="${TLC_HEAP:-2g}"
jar="${TLA_JAR-}"

[ -n "$jar" ] || die "set TLA_JAR to the path of tla2tools.jar"
[ -f "$jar" ] || die "set TLA_JAR to the path of tla2tools.jar (no file at $jar)"
jar="$(cd "$(dirname "$jar")" && pwd)/$(basename "$jar")"
java "-Xmx$heap" -version >/dev/null 2>&1 || die "java does not run: put a JDK on PATH and check TLC_HEAP ($heap)"
[ -f "$expected" ] || die "set MODEL_EXPECTED to an expectations file (no file at $expected)"

# The whole file is checked before anything runs, so a mistyped line cannot drop a model without a word.
runs=()
while read -r config module want tier rest || [ -n "$config" ]; do
	case "$config" in '' | '#'*) continue ;; esac
	ok=1
	case "$want" in pass | fail:?*) ;; *) ok=0 ;; esac
	case "$tier" in quick | nightly) ;; *) ok=0 ;; esac
	[ "$ok" = 1 ] && [ -z "$rest" ] ||
		die "bad line in $expected, want '<config> <module> pass|fail:<promise> quick|nightly': $config $module $want $tier $rest"
	[ "$tier" = nightly ] && [ "$all" = 0 ] && continue
	runs+=("$config $module $want")
done <"$expected"
[ "${#runs[@]}" -gt 0 ] || die "no model to run in $expected"

# TLC runs on copies in a temporary folder, so nothing it writes can land in specs/.
work="$(mktemp -d "${TMPDIR:-/tmp}/model.XXXXXX")" || die "cannot make a temporary folder"
pid=
cleanup() {
	if [ -n "$pid" ]; then
		kill "$pid" 2>/dev/null
		wait "$pid" 2>/dev/null
	fi
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
cp "$specs"/*.tla "$specs"/*.cfg "$work"/ || die "cannot copy the models from $specs"

# The temporal properties a config names, one per line.
properties() {
	awk '{ sub(/\\\*.*/, "") }
	{
		for (i = 1; i <= NF; i++) {
			if ($i == "PROPERTY" || $i == "PROPERTIES") on = 1
			else if ($i ~ /^(SPECIFICATION|INIT|NEXT|CONSTANTS?|INVARIANTS?|CONSTRAINTS?|ACTION_CONSTRAINTS?|SYMMETRY|VIEW|ALIAS|POSTCONDITION|CHECK_DEADLOCK)$/) on = 0
			else if (on) print $i
		}
	}' "$1"
}

# How a run ended, in the words of expected.txt: pass, fail:<promise>, or why there is no verdict.
verdict() { # <log> <config file> <TLC exit status>
	local name=
	case "$3" in
	0)
		if grep -q '^Model checking completed\. No error has been found\.' "$1"; then
			echo pass
			return
		fi
		;;
	12) # a safety violation: TLC names the invariant
		name="$(sed -n 's/^Error: Invariant \([A-Za-z0-9_]*\) is violated.*/\1/p' "$1" | head -n 1)"
		;;
	13) # a liveness violation: TLC does not name the property, so the config must have only one
		if grep -q '^Error: Temporal properties were violated\.' "$1"; then
			name="$(properties "$2")"
			case "$name" in *$'\n'*) name= ;; esac
		fi
		;;
	esac
	if [ -n "$name" ]; then
		echo "fail:$name"
		return
	fi
	echo "no verdict (TLC exit $3: $(grep -m 1 -A 1 -E '^(Error:|\*\*\* )|Exception' "$1" | tr '\n' ' ' | cut -c 1-200))"
}

bad=0
for run in "${runs[@]}"; do
	read -r config module want <<<"$run"
	log="$work/$config.log"
	start=$SECONDS
	# In the background so that a signal to this script stops TLC at once. The property turns off TLC's usage
	# statistics, the one thing it would send over the network.
	(cd "$work" && exec java "-Xmx$heap" -XX:+UseParallelGC "-Djava.io.tmpdir=$work" \
		-Dutil.ExecutionStatisticsCollector.id=NO_STATISTICS -cp "$jar" tlc2.TLC \
		-workers "$workers" -metadir "$work/states" -config "$config.cfg" "$module.tla") >"$log" 2>&1 &
	pid=$!
	wait "$pid"
	status=$?
	pid=
	got="$(verdict "$log" "$work/$config.cfg" "$status")"
	rm -rf "$work/states" # millions of states: not kept until the end
	took="$((SECONDS - start))s"
	if [ "$got" = "$want" ]; then
		printf '%-30s %-24s as expected  %s\n' "$config" "$want" "$took"
	else
		bad=$((bad + 1))
		printf '%-30s %-24s MISMATCH     %s  got %s\n' "$config" "$want" "$took" "$got"
	fi
done

if [ "$bad" -gt 0 ]; then
	echo "model: $bad of ${#runs[@]} did not end as expected"
	exit 1
fi
echo "model: ${#runs[@]} of ${#runs[@]} as expected"
