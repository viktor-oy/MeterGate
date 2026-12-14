// SPDX-License-Identifier: (MIT OR GPL-2.0)
//
// XDP shield: drops TCP to the proxy port from IPv4 sources that user space has blocked.
// User space decides who to block (repeated 401s); the kernel only enforces, before an skb exists.

#include <linux/bpf.h>
#include <linux/if_ether.h>
#include <linux/in.h>
#include <linux/ip.h>
#include <linux/tcp.h>
#include <bpf/bpf_endian.h>
#include <bpf/bpf_helpers.h>

// Set at load time. Only this port is filtered, so a blocked IP still reaches metrics and Redis.
volatile const __u16 proxy_port = 0;

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, __u32);   // IPv4 source address, as on the wire
	__type(value, __u64); // blocked until, in bpf_ktime_get_ns (CLOCK_MONOTONIC) nanoseconds
} blocklist SEC(".maps");

enum { COUNT_PASS, COUNT_DROP, COUNT_MAX };

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, COUNT_MAX);
	__type(key, __u32);
	__type(value, __u64); // packets to the proxy port
} counters SEC(".maps");

static __always_inline int count(__u32 idx, int action)
{
	__u64 *n = bpf_map_lookup_elem(&counters, &idx);
	if (n)
		(*n)++;
	return action;
}

SEC("xdp")
int xdp_shield(struct xdp_md *ctx)
{
	void *data = (void *)(long)ctx->data;
	void *end = (void *)(long)ctx->data_end;

	struct ethhdr *eth = data;
	if ((void *)(eth + 1) > end || eth->h_proto != bpf_htons(ETH_P_IP))
		return XDP_PASS;

	struct iphdr *ip = (void *)(eth + 1);
	if ((void *)(ip + 1) > end || ip->protocol != IPPROTO_TCP || ip->ihl < 5)
		return XDP_PASS;

	struct tcphdr *tcp = (void *)ip + ip->ihl * 4;
	if ((void *)(tcp + 1) > end || tcp->dest != bpf_htons(proxy_port))
		return XDP_PASS;

	__u32 src = ip->saddr;
	__u64 *until = bpf_map_lookup_elem(&blocklist, &src);
	if (until && *until > bpf_ktime_get_ns())
		return count(COUNT_DROP, XDP_DROP);
	return count(COUNT_PASS, XDP_PASS);
}

char __license[] SEC("license") = "Dual MIT/GPL";
