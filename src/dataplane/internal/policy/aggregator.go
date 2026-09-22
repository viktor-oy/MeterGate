package policy

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
	"github.com/redis/go-redis/v9"
)

// StartBackgroundAggregator spins up the async worker that calculates SUM(shard_0..shard_9)
// and updates the local L1 cache every 100ms.
// Note: This file contains acceptable background allocations (slices for MGET and pipelines)
// and is explicitly excluded from the zero-allocation hot path check.
func (rl *RateLimiter) StartBackgroundAggregator(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		// SHADOW MAP (Lock-Free Thread-Local State):
		// This map tracks IdleTicks and TTL state exclusively inside the aggregator goroutine.
		// By keeping this state private, we completely eliminate Write-Lock contention on the
		// hot-path targetShards map during active traffic.
		type AggregatorState struct {
			LastExpireWindow  int64
			PrevExpireWindows []int64 // Queue of active rolled-over windows awaiting a confirmed EXPIRE pipeline sweep
			ExpiredShards     uint64  // Bitmask of salt shards (0..63) that have already received EXPIRE in the current window
			WindowActive      bool    // True if the current window saw traffic (via Track or Redis discovery)
			IdleTicks         int
		}
		shadowMap := make(map[TargetKey]AggregatorState)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var pipeline redis.Pipeliner
				hasPipeline := false
				// Targets whose PrevExpireWindows were queued into this tick's pipeline. Only these may have
				// their pending rollover sweeps cleared on success: a target skipped this tick (read failure)
				// still has un-sent windows that must survive until a pipeline actually carries them.
				var sweptTargets map[TargetKey]struct{}
				var lastReadErr error // surfaced once per tick to avoid 10 logs/sec/target during an outage

				// Iterate through all shards of tracked active targets
				for i := 0; i < len(rl.targetShards); i++ {
					tShard := rl.targetShards[i]
					tShard.RLock()
					// Copy keys/values to avoid holding the lock during Redis network I/O
					targets := make([]ActiveTarget, 0, len(tShard.data))
					for _, val := range tShard.data {
						targets = append(targets, val)
					}
					tShard.RUnlock()

					for _, target := range targets {
						window := time.Now().Unix() / target.Divisor
						var sum int64
						readFailed := false
						key := TargetKey{TenantID: target.TenantID, RouteID: target.RouteID}
						state := shadowMap[key]

						// Window Rollover Tracking:
						// When the time window advances, LastExpireWindow advances immediately to stay in wall-clock
						// sync across DP instances, while active previous windows are pushed into PrevExpireWindows
						// until pipeline.Exec succeeds. Windows with zero traffic are skipped entirely.
						if state.LastExpireWindow > 0 && window > state.LastExpireWindow {
							if state.WindowActive || target.LastActiveWindow == state.LastExpireWindow {
								state.PrevExpireWindows = append(state.PrevExpireWindows, state.LastExpireWindow)
							}
							if target.LastActiveWindow > state.LastExpireWindow && target.LastActiveWindow < window {
								state.PrevExpireWindows = append(state.PrevExpireWindows, target.LastActiveWindow)
							}
							state.ExpiredShards = 0
							state.WindowActive = false
						}
						state.LastExpireWindow = window
						if target.LastActiveWindow == window {
							state.WindowActive = true
						}

						ttl := time.Duration(target.Divisor*2) * time.Second

						// Shard Inspection & Key Discovery:
						// EXPIRE commands are strictly forbidden on the hot path (ratelimit.go) because go-redis
						// methods like Pipeline() or EvalSha() inherently allocate memory on the heap.
						// Instead, the background aggregator detects active shards every 100ms and sets EXPIRE here.
						if target.ShardCount == 1 {
							// Dedicated Single-Shard Fast Path (ShardCount == 1):
							// Standard plans do not use multi-shard salting. A dedicated path is chosen here because:
							// 1. Zero Allocations: Avoids allocating temporary string and buffer pointer slices.
							// 2. Protocol Efficiency: Dispatches a single GET command rather than multi-bulk MGET framing.
							// 3. Cluster Slot Safety: Guarantees direct single-slot routing without CROSSSLOT hazards in Redis Cluster.
							k, bufPtr := FormatRateLimitKey(target.TenantID, target.RouteID, 0, window)

							startRedis := time.Now()
							val, err := rl.client.Get(ctx, k).Int64()
							telemetry.RedisOperationDuration.WithLabelValues("GET").Observe(time.Since(startRedis).Seconds())

							if err == nil {
								sum = val
								state.WindowActive = true
								// Set TTL once on the active key as soon as traffic is observed
								if (state.ExpiredShards & 1) == 0 {
									if pipeline == nil {
										pipeline = rl.client.Pipeline()
									}
									kExp := "metergate:rate:" + target.TenantID + ":" + target.RouteID + ":" + strconv.FormatInt(window, 10) + ":0"
									pipeline.Expire(ctx, kExp, ttl)
									hasPipeline = true
									state.ExpiredShards |= 1
								}
							} else if !errors.Is(err, redis.Nil) {
								// redis.Nil only means "no traffic yet" (a legitimate zero); anything else is a real failure.
								readFailed = true
								lastReadErr = err
							}

							// PERF: Since bufPtr is already a heap pointer from the pool, passing it to
							// sync.Pool.Put(interface{}) does not allocate a new interface wrapper on the heap.
							redisKeyPool.Put(bufPtr)
						} else {
							// Multi-Shard Salting Path (ShardCount > 1):
							// For Enterprise plans, traffic is salted across shard_0..shard_N to avoid single-key Redis hotspots.
							keys := make([]string, target.ShardCount)
							bufPtrs := make([]*[]byte, target.ShardCount)
							for j := 0; j < target.ShardCount; j++ {
								k, bufPtr := FormatRateLimitKey(target.TenantID, target.RouteID, j, window)
								keys[j] = k
								bufPtrs[j] = bufPtr
							}

							startRedis := time.Now()
							vals, err := rl.client.MGet(ctx, keys...).Result()
							telemetry.RedisOperationDuration.WithLabelValues("MGET").Observe(time.Since(startRedis).Seconds())

							if err != nil || len(vals) != target.ShardCount {
								readFailed = true
								lastReadErr = err
							} else {
								for j, v := range vals {
									if v != nil {
										state.WindowActive = true
										if str, ok := v.(string); ok {
											parsed, _ := strconv.ParseInt(str, 10, 64)
											sum += parsed
										}
										// If shard j exists in Redis and has not yet had EXPIRE queued in this window,
										// pipeline an EXPIRE command. The bitmask ensures at most one EXPIRE per shard per window.
										if j < 64 && (state.ExpiredShards&(1<<j)) == 0 {
											if pipeline == nil {
												pipeline = rl.client.Pipeline()
											}
											kExp := "metergate:rate:" + target.TenantID + ":" + target.RouteID + ":" + strconv.FormatInt(window, 10) + ":" + strconv.Itoa(j)
											pipeline.Expire(ctx, kExp, ttl)
											hasPipeline = true
											state.ExpiredShards |= (1 << j)
										}
									}
								}
							}

							for _, ptr := range bufPtrs {
								redisKeyPool.Put(ptr)
							}
						}

						// Fail-safe on Redis read errors: an unreadable sum is NOT zero traffic. Skip this target for the
						// tick so we neither overwrite L1 with 0 (which would fail open and stop enforcing limits) nor count
						// the tick as idle (which would evict live tenants after a 60s outage). shadowMap is intentionally
						// not updated: any rollover/EXPIRE work is re-detected next tick.
						if readFailed {
							continue
						}

						// TODO: see if PrevExpireWindows has a limit
						// Queue EXPIRE for all pending active previous windows.
						for _, prevWin := range state.PrevExpireWindows {
							if pipeline == nil {
								pipeline = rl.client.Pipeline()
							}
							for j := 0; j < target.ShardCount; j++ {
								prevK := "metergate:rate:" + target.TenantID + ":" + target.RouteID + ":" + strconv.FormatInt(prevWin, 10) + ":" + strconv.Itoa(j)
								pipeline.Expire(ctx, prevK, ttl)
							}
							hasPipeline = true
						}
						if len(state.PrevExpireWindows) > 0 {
							if sweptTargets == nil {
								sweptTargets = make(map[TargetKey]struct{})
							}
							sweptTargets[key] = struct{}{}
						}

						// Memory Leak Prevention & Inactive Tenant Eviction:
						// Active targets are tracked in local memory to enable zero-allocation lock-free reads on the hot path.
						// However, ephemeral tenants or one-off API routes that receive traffic and then cease will permanently
						// leak memory in targetShards, sumShards, and shadowMap if never cleaned up.
						//
						// Invariants:
						// - Each ticker cycle represents 100ms.
						// - 600 consecutive idle ticks (sum == 0 across all salt shards in Redis) represents 60 continuous seconds of silence.
						// - Once 60s of silence is observed (and no pending rollover EXPIREs remain), the target is evicted from both
						//   the read-path targetShards and the decision-path sumShards.
						// - Concurrency Guarantee: We intentionally acquire Write Locks (Lock()) during eviction. Because this only executes
						//   after 60 seconds of complete inactivity for this specific route, lock contention against the HTTP hot path
						//   for active routes is mathematically zero.
						if sum == 0 {
							state.IdleTicks++
						} else {
							state.IdleTicks = 0
						}

						if state.IdleTicks > 600 && len(state.PrevExpireWindows) == 0 {
							tShard.Lock()
							// Re-check under the write lock: a request may have called Track() after our snapshot
							// (marking a new active window). Evicting it then would orphan the key its INCR creates
							// (no aggregator would ever EXPIRE it) if no further traffic re-registers the target.
							if current, ok := tShard.data[key]; ok && current.LastActiveWindow != target.LastActiveWindow {
								tShard.Unlock()
								state.IdleTicks = 0
								shadowMap[key] = state
								continue
							}
							delete(tShard.data, key)
							tShard.Unlock()

							sShard := rl.sumShards[rl.getShardIndex(target.TenantID, target.RouteID)]
							sShard.Lock()
							delete(sShard.data, key)
							sShard.Unlock()

							delete(shadowMap, key)

							continue // Evicted from memory; skip L1 update
						}

						shadowMap[key] = state

						// Publish authoritative aggregated sum to local L1 decision cache
						sShard := rl.sumShards[rl.getShardIndex(target.TenantID, target.RouteID)]
						sShard.Lock()
						sShard.data[key] = int(sum)
						sShard.Unlock()
					}
				}

				if lastReadErr != nil {
					slog.WarnContext(ctx, "aggregator Redis read failed; keeping last known L1 sums", "error", lastReadErr)
				}

				// Execute Batched TTL Pipeline:
				// All queued EXPIRE commands across all active targets are dispatched in a single TCP round-trip.
				if hasPipeline && pipeline != nil {
					startExec := time.Now()
					_, err := pipeline.Exec(ctx)
					telemetry.RedisOperationDuration.WithLabelValues("PIPELINE_EXPIRE").Observe(time.Since(startExec).Seconds())
					if err != nil {
						slog.ErrorContext(ctx, "failed to execute Redis EXPIRE pipeline", "error", err)
					}
					for k, s := range shadowMap {
						if err != nil {
							// The bits in ExpiredShards were set optimistically while queueing. Since the TTLs may not
							// have been applied, clear them all: the next 100ms tick re-detects the live keys and re-sends
							// EXPIRE. PrevExpireWindows is retained so failed window-rollover sweeps are also retried.
							s.ExpiredShards = 0
						} else if _, swept := sweptTargets[k]; swept {
							s.PrevExpireWindows = s.PrevExpireWindows[:0]
						}
						shadowMap[k] = s
					}
				}
			}
		}
	}()
}
