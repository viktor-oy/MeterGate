#!/bin/sh
# Runs inside the pinned Go builder (make bpf-generate): installs the pinned clang/libbpf and
# regenerates the XDP object and its Go bindings. $1 is the list of pinned apt packages.
set -eu
apt-get update -qq
apt-get install -y -qq --no-install-recommends $1 >/dev/null
ln -sf /usr/bin/clang-14 /usr/local/bin/clang
ln -sf /usr/bin/llvm-strip-14 /usr/local/bin/llvm-strip
# asm/types.h lives in the multiarch include dir, which clang -target bpf does not search.
BPF_ARCH_INCLUDE="/usr/include/$(uname -m)-linux-gnu" go generate ./internal/shield
