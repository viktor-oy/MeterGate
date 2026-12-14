package engine

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// pinnedThreads counts this process's threads whose affinity is a single CPU, leaving out the
// main thread when withMain is false.
func pinnedThreads(t *testing.T, withMain bool) int {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	main := strconv.Itoa(os.Getpid())
	for _, task := range tasks {
		if !withMain && task.Name() == main {
			continue
		}
		b, err := os.ReadFile("/proc/self/task/" + task.Name() + "/status")
		if err != nil {
			continue // thread exited
		}
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "Cpus_allowed_list:"); ok && !strings.ContainsAny(v, "-,") {
				n++
			}
		}
	}
	return n
}

func TestReactor_PinsLoopThreads(t *testing.T) {
	cpus, err := allowedCPUs()
	if err != nil || len(cpus) < 2 {
		t.Skipf("needs 2+ CPUs, have %v (%v)", cpus, err)
	}
	before := pinnedThreads(t, true) // a main thread wedged by an earlier run stays pinned
	up := newFakeUpstream(t)
	r := startEngine(t, up.addr(), func(c *Config) { c.PinCPUs = true; c.Loops = 2 })
	eventually(t, "two pinned loop threads", func() bool { return pinnedThreads(t, true) == before+2 })
	if resp, body := dialClient(t, r.addr).get("/", ""); resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("pinned engine: %d %q", resp.StatusCode, body)
	}
	r.stop(t)
	// Pinned threads exit with their loop instead of going back to the scheduler. A loop that ran
	// on the main thread can't take it down; the runtime wedges that thread rather than reuse it.
	eventually(t, "pinned threads to exit", func() bool { return pinnedThreads(t, false) == 0 })
}

func TestListen_SpreadsAcrossReusePortSockets(t *testing.T) {
	lns, port, err := listen(0, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, ln := range lns {
			unix.Close(ln.fd)
		}
	}()
	if len(lns) != 4 || port == 0 {
		t.Fatalf("got %d listeners on port %d, want 4 on one port", len(lns), port)
	}
	for _, ln := range lns {
		if ln.refs.Load() != 1 {
			t.Fatal("each Linux loop owns its listener")
		}
	}
}
