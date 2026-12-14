package shield

// Regenerate with `make bpf-generate` (clang in the pinned builder image). The output is committed.
//go:generate go tool bpf2go -tags linux -target bpfel -cflags "-O2 -g -Wall -Werror -I$BPF_ARCH_INCLUDE" xdpShield bpf/xdp_shield.c
