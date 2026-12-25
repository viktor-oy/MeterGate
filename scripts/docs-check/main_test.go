package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Two-Tier Quota Aggregation (Redis Off the Request Path)": "two-tier-quota-aggregation-redis-off-the-request-path",
		"Deterministic Development Environment (`mise`)":          "deterministic-development-environment-mise",
		"Synchronisation Contract (Control Plane → Data Plane)":   "synchronisation-contract-control-plane--data-plane",
		"Escape-Analysis Gate on Go 1.25+":                        "escape-analysis-gate-on-go-125",
		"I/O Engines: Own Event Loops, Thread-per-Core":           "io-engines-own-event-loops-thread-per-core",
		"`SHIELD_IFACE` and [the shield](x.md)":                   "shield_iface-and-the-shield",
	} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheck(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "# Top\n"+
		"[ok](docs/a.md) [ok](docs/a.md#second-part) [ok](docs/a.md#dup-1) [ok](#top) [ok](src/) [ok](/docs/a.md)\n"+
		"[ok](https://example.com/x.md) [ok](mailto:x@example.com) [ok](src/main.go#L3)\n"+
		"[bad](docs/missing.md) [bad](docs/a.md#nope) [bad](#nowhere)\n"+
		"[bad](report.md)\n"+
		"`[not a link](inline.md)`\n"+
		"```md\n[not a link](fenced.md)\n```\n"+
		"[ref]: docs/gone.md\n")
	write("docs/a.md", "# A\n## Second Part ##\n## Dup\n## Dup\n[up](../README.md) [bad](../../outside.md)\n")
	write("src/main.go", "package main\n")
	write("report.md", "on disk, but gitignored\n") // not in the file list below

	got, checked, err := check(root, []string{"README.md", "docs/a.md", "src/main.go"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"README.md:4: docs/missing.md: no such file in the repo (missing, or ignored by git)",
		"README.md:4: docs/a.md#nope: no heading for #nope",
		"README.md:4: #nowhere: no heading for #nowhere",
		"README.md:5: report.md: no such file in the repo (missing, or ignored by git)",
		"README.md:10: docs/gone.md: no such file in the repo (missing, or ignored by git)",
		"docs/a.md:5: ../../outside.md: outside the repository",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("problems:\n got %q\nwant %q", got, want)
	}
	if checked != 2 {
		t.Errorf("checked %d Markdown files, want 2", checked)
	}
}
