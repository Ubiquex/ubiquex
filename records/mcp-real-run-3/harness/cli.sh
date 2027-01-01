#!/bin/sh
# cli.sh <work> <out>: what the CLI says of the stacks. ubx verify by the engine that
# the run was made with, and of the first two also by the one with the fixes.
work=$1 out=$2
for run in one two three four; do
	bin=ubx; case $run in one | two) bin=ubx-ef3fb1a ;; esac
	cd "$work/runs/$run/stack" || exit 1
	"$work/bin/$bin" verify >"$out/verify-$run.txt" 2>&1
	echo "exit $?" >>"$out/verify-$run.txt"
	case $run in one | two)
		"$work/bin/ubx" verify >"$out/verify-$run-with-the-fixes.txt" 2>&1
		echo "exit $?" >>"$out/verify-$run-with-the-fixes.txt" ;;
	esac
done
