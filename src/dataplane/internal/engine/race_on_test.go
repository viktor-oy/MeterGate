//go:build race

package engine

// sync.Pool drops items at random under -race, so alloc counts are meaningless there.
const raceEnabled = true
