#!/bin/sh
# coverage-summary.sh <coverage.out>: print a Go cover profile as a markdown
# table, total first, then one row per package. CI's test job writes it to
# the job summary. It only reports: a low figure is not a failure.
#
# The profile's lines are "<file>:<range> <statements> <times run>". A
# package's figure counts only its own tests (no -coverpkg), so one that
# other packages' tests exercise can still show 0%.
set -eu
[ $# -eq 1 ] || { echo "usage: coverage-summary.sh <coverage.out>" >&2; exit 2; }

rows=$(awk '
	/^mode: / { next }
	{
		pkg = $1
		sub(/\/[^\/]*$/, "", pkg)                      # drop the file and range
		sub(/^github\.com\/[^\/]*\/[^\/]*\//, "", pkg) # drop the module path
		all[pkg] += $2
		if ($3 > 0) hit[pkg] += $2
	}
	END { for (p in all) print p, hit[p] + 0, all[p] }
' "$1" | LC_ALL=C sort)
[ -n "$rows" ] || { echo "coverage-summary: no coverage data in $1" >&2; exit 1; }

printf '%s\n' "$rows" | awk '
	{
		hit += $2; all += $3
		out = out sprintf("| `%s` | %.1f%% | %d/%d |\n", $1, 100 * $2 / $3, $2, $3)
	}
	END {
		print "| Package | Coverage | Statements |"
		print "|---|---:|---:|"
		printf "| **Total** | **%.1f%%** | %d/%d |\n%s", 100 * hit / all, hit, all, out
	}
'
