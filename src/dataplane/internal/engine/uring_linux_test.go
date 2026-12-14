package engine

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// needUring skips when this kernel or sandbox refuses io_uring, unless TEST_IO_URING says it must work.
func needUring(t *testing.T) {
	t.Helper()
	if err := probeUring(); err != nil {
		if os.Getenv("TEST_IO_URING") == "available" {
			t.Fatalf("io_uring: %v", err)
		}
		t.Skipf("io_uring: %v", err)
	}
}

func TestUringABI_MatchesKernelLayouts(t *testing.T) {
	var e sqe
	for _, c := range []struct {
		what      string
		got, want uintptr
	}{
		{"sizeof io_uring_sqe", unsafe.Sizeof(sqe{}), 64},
		{"sizeof io_uring_cqe", unsafe.Sizeof(cqe{}), 16},
		{"sizeof io_uring_params", unsafe.Sizeof(uringParams{}), 120},
		{"sizeof io_uring_getevents_arg", unsafe.Sizeof(geteventsArg{}), 24},
		{"sizeof io_uring_buf", unsafe.Sizeof(bufRingEntry{}), 16},
		{"sizeof io_uring_buf_reg", unsafe.Sizeof(bufReg{}), 40},
		{"sizeof io_uring_probe", unsafe.Sizeof(uringProbeResult{}), 16 + 256*8},
		{"sqe.off", unsafe.Offsetof(e.off), 8},
		{"sqe.addr", unsafe.Offsetof(e.addr), 16},
		{"sqe.len", unsafe.Offsetof(e.len), 24},
		{"sqe.op_flags", unsafe.Offsetof(e.opFlags), 28},
		{"sqe.user_data", unsafe.Offsetof(e.userData), 32},
		{"sqe.buf_group", unsafe.Offsetof(e.bufGroup), 40},
		{"params.sq_off", unsafe.Offsetof(uringParams{}.sqOff), 40},
		{"params.cq_off", unsafe.Offsetof(uringParams{}.cqOff), 80},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.what, c.got, c.want)
		}
	}
	if o, slot, tag := op(userData(opURecv, 1<<24-1, 1<<32-1)), int32(uint32(userData(opURecv, 1<<24-1, 0))>>8), uint32(userData(opCSend, 0, 7)>>32); o != opURecv || slot != 1<<24-1 || tag != 7 {
		t.Errorf("user data round trip: op %d slot %d tag %d", o, slot, tag)
	}
}

func TestUring_UnsupportedFallsBackToEpoll(t *testing.T) {
	orig := uringProbe
	uringProbe = func() error { return unix.ENOSYS }
	t.Cleanup(func() { uringProbe = orig })

	up := newFakeUpstream(t)
	r := startEngine(t, "auto", up.addr(), nil)
	if r.e.Name() != "epoll" {
		t.Fatalf("auto picked %q without io_uring, want epoll", r.e.Name())
	}
	if resp, body := dialClient(t, r.addr).get("/", ""); resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("fallback engine: %d %q", resp.StatusCode, body)
	}
	if _, err := New(Config{Name: "io_uring", Upstream: up.addr(), Policy: &syncPolicy{}}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("IO_ENGINE=io_uring without io_uring: %v, want ErrUnsupported", err)
	}
}

// TEST_IO_URING says what the sandbox allows: "available" (seccomp=unconfined) or "blocked"
// (Docker's default seccomp profile). make test-dp-linux runs both.
func TestFallback_SandboxPicksEngine(t *testing.T) {
	want := map[string]string{"available": "io_uring", "blocked": "epoll"}[os.Getenv("TEST_IO_URING")]
	if want == "" {
		t.Skip("set TEST_IO_URING=available|blocked")
	}
	up := newFakeUpstream(t)
	r := startEngine(t, "auto", up.addr(), nil)
	if r.e.Name() != want {
		t.Fatalf("auto picked %q, want %q", r.e.Name(), want)
	}
	if resp, body := dialClient(t, r.addr).get("/", ""); resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
}

// shrinkRings makes the provided-buffer groups tiny so recvs run out of buffers under load.
func shrinkRings(t *testing.T, clientN, clientSize, upN, upSize int) {
	a, b, c, d := ringClientBufs, ringClientBufSize, ringUpBufs, ringUpBufSize
	ringClientBufs, ringClientBufSize, ringUpBufs, ringUpBufSize = clientN, clientSize, upN, upSize
	t.Cleanup(func() { ringClientBufs, ringClientBufSize, ringUpBufs, ringUpBufSize = a, b, c, d })
}

func uringStatsOf(e Engine) uringStats {
	var s uringStats
	for _, l := range e.(*uringEngine).loops {
		s.clientStarved += l.stats.clientStarved
		s.upstreamStarved += l.stats.upstreamStarved
	}
	return s
}

// With four tiny buffers per group, recvs keep hitting ENOBUFS and parked client bytes force the
// multishot recv to be cancelled and re-armed. Every byte must still arrive, in order.
func TestUring_SurvivesBufferStarvation(t *testing.T) {
	needUring(t)
	shrinkRings(t, 4, 512, 4, 1024)
	up := newFakeUpstream(t)
	r := startEngine(t, "io_uring", up.addr(), func(c *Config) { c.Loops = 1 })

	body := bytes.Repeat([]byte("b"), 48<<10)
	// A body, then two pipelined requests: they wait in ring buffers while the first is upstream.
	burst := append([]byte("POST /echo HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"), body...)
	burst = append(burst, "GET /big HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\nGET / HTTP/1.1\r\nHost: gw\r\nx-api-key: k1\r\n\r\n"...)

	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("tcp", r.addr)
			if err != nil {
				failed.Add(1)
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(30 * time.Second))
			br := bufio.NewReader(c)
			for j := 0; j < 2; j++ {
				if _, err := c.Write(burst); err != nil {
					failed.Add(1)
					return
				}
				for _, want := range []int{2, len(bigBody), 2} {
					resp, err := http.ReadResponse(br, nil)
					if err != nil {
						t.Errorf("read: %v", err)
						failed.Add(1)
						return
					}
					n, _ := io.Copy(io.Discard, resp.Body)
					if resp.StatusCode != 200 || n != int64(want) {
						t.Errorf("status %d, %d bytes, want %d", resp.StatusCode, n, want)
						failed.Add(1)
					}
				}
			}
		}()
	}
	wg.Wait()
	r.stop(t)
	if failed.Load() != 0 {
		t.Fatalf("%d exchanges failed", failed.Load())
	}
	s := uringStatsOf(r.e)
	t.Logf("ENOBUFS: client %d, upstream %d", s.clientStarved, s.upstreamStarved)
	if s.clientStarved == 0 || s.upstreamStarved == 0 {
		t.Fatalf("buffers never ran out (client %d, upstream %d): the test no longer covers re-arming", s.clientStarved, s.upstreamStarved)
	}
}
