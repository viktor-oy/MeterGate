# Per-package statement coverage from a -coverpkg profile. A block counts as covered if any test
# binary ran it (each binary writes its own copy). Generated bpf2go bindings are left out. Fails
# when a package in pkgs is under min%.
#   awk -v min=85 -v pkgs="internal/engine internal/policy" -f scripts/cover.awk cover.out
NR > 1 && $1 !~ /_bpfe[lb]\.go:/ {
	split($1, loc, ":")
	pkg = loc[1]
	sub(/\/[^\/]*$/, "", pkg)
	sub(/.*\/src\/dataplane\//, "", pkg)
	stmts[$1] = $2
	owner[$1] = pkg
	if ($3 > 0) hit[$1] = 1
}
END {
	for (b in stmts) {
		total[owner[b]] += stmts[b]
		if (b in hit) covered[owner[b]] += stmts[b]
	}
	n = split(pkgs, gated, " ")
	for (i = 1; i <= n; i++) gate[gated[i]] = 1
	failed = 0
	for (p in total) {
		pct = 100 * covered[p] / total[p]
		mark = ""
		if (p in gate) {
			mark = (pct < min) ? "  FAIL (< " min "%)" : "  ok"
			if (pct < min) failed = 1
		}
		printf "%-22s %5.1f%%%s\n", p, pct, mark
	}
	exit failed
}
