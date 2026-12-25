# Operations

## Linux Debugging Cheatsheet

The compose Data Plane runs in a Linux VM (Colima on macOS). The VM lacks `strace` and `bpftool`, so join the Data Plane's namespaces from a throwaway debug container instead:

```bash
docker run --rm -it --privileged \
  --pid=container:metergate-dataplane-1 --net=container:metergate-dataplane-1 \
  golang:1.27.1-bookworm bash
apt-get update && apt-get install -y strace=6.1-0.1 bpftool=7.1.0+6.1.194-1   # bookworm versions; bump if apt no longer has them
P=$(pgrep -f dataplane | head -1)
```

| Question | Command | What to look for |
|---|---|---|
| Which syscalls does each engine make? | `strace -f -c -e trace=io_uring_enter,epoll_pwait -p $P` | io_uring: about 10 `io_uring_enter`/s per idle loop, each a 100ms timeout returning `ETIME`. Remaining `epoll_pwait` calls are Go's own netpoller (`:6060`, Redis), not our loops |
| What is a ring doing? | `ls -l /proc/$P/fd \| grep io_uring`, then `cat /proc/$P/fdinfo/<fd>` | `SqHead`/`SqTail`, `CqHead`/`CqTail`, registered buffer rings |
| Are loops pinned? Any io-wq threads? | `grep -H Cpus_allowed_list /proc/$P/task/*/status`; `ps -T -p $P` | One CPU per loop thread with `IO_PIN_CPUS=true`; no `iou-wrk-*` threads |
| Is XDP attached? Who is blocked? | `bpftool net show dev eth0`; `bpftool map dump name blocklist`; `bpftool map dump name counters` | `xdp: eth0 generic`; blocked IPs with their deadline; per-CPU pass/drop counts |
| Is backpressure working? | `ss -tni` | A slow client shows `rwnd_limited` and a full Send-Q toward it, while the gateway's upstream socket holds unread bytes in Recv-Q instead of buffering them in memory |

On macOS (kqueue, native `make dev`): the listen backlog is capped by `kern.ipc.somaxconn` (128), so a burst of hundreds of new connections gets some reset by the kernel. Raise it with `sudo sysctl kern.ipc.somaxconn=1024` before load tests. Repeated stress runs against the fixed whoami port can also exhaust ephemeral ports (TIME_WAIT lasts 30s) and show up as 502s; wait 30s between runs.
