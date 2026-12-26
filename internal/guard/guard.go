// Package guard implements the GD32F303VG SPI flash-wear protection guard for
// Anker SOLIX usage_mode writes: allowlist, idempotency, cooldown, and rolling 24h cap.
package guard

import (
	"fmt"
	"sync"
	"time"

	"github.com/0Bu/solarbank-bot/internal/solix"
)

// Decision is the outcome of evaluating a usage_mode write request.
type Decision struct {
	Allowed bool
	NoOp    bool
	Reason  string // canonical machine-readable string exposed via last_write_result
}

// Guard enforces write safety limits across concurrent command handlers.
type Guard struct {
	cooldown     time.Duration
	maxWrites24h int
	now          func() time.Time

	mu              sync.Mutex
	writeTimestamps []time.Time
	lastWriteAt     time.Time
	lastWriteResult string
}

// New creates a flash-wear Guard with the given cooldown and rolling 24h cap.
func New(cooldown time.Duration, maxWrites24h int, now func() time.Time) *Guard {
	if now == nil {
		now = time.Now
	}
	return &Guard{
		cooldown:        cooldown,
		maxWrites24h:    maxWrites24h,
		now:             now,
		lastWriteResult: "none",
	}
}

// Evaluate checks whether transitioning from current -> target (requiring
// plannedWrites API calls, 1 normally or 2 when deactivating a backup overlay)
// is permitted. It does NOT consume budget; call RecordSuccess or RecordError
// after executing the cloud write.
func (g *Guard) Evaluate(currentKnown bool, current, target solix.UsageMode, plannedWrites int) Decision {
	g.mu.Lock()
	defer g.mu.Unlock()

	if !target.IsWritable() {
		res := "rejected:disallowed_mode"
		g.lastWriteResult = res
		return Decision{Allowed: false, Reason: res}
	}
	if !currentKnown {
		res := "rejected:state_unknown"
		g.lastWriteResult = res
		return Decision{Allowed: false, Reason: res}
	}
	if current == target {
		res := fmt.Sprintf("noop:already_%s", target.String())
		g.lastWriteResult = res
		return Decision{Allowed: false, NoOp: true, Reason: res}
	}

	now := g.now()
	g.pruneLocked(now)

	if g.cooldown > 0 && !g.lastWriteAt.IsZero() && now.Sub(g.lastWriteAt) < g.cooldown {
		res := "rejected:cooldown"
		g.lastWriteResult = res
		return Decision{Allowed: false, Reason: res}
	}

	if plannedWrites < 1 {
		plannedWrites = 1
	}
	if len(g.writeTimestamps)+plannedWrites > g.maxWrites24h {
		res := "rejected:cap_24h"
		g.lastWriteResult = res
		return Decision{Allowed: false, Reason: res}
	}

	return Decision{Allowed: true, Reason: "allowed"}
}

// RecordWrites records actual set_site_device_param API calls performed (even
// if a second step fails, the flash erase of step 1 still happened) and updates
// last_write_result.
func (g *Guard) RecordWrites(count int, result string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	g.pruneLocked(now)
	for range count {
		g.writeTimestamps = append(g.writeTimestamps, now)
	}
	if count > 0 {
		g.lastWriteAt = now
	}
	if result != "" {
		g.lastWriteResult = result
	}
}

// RecordRejection records a rejected command (e.g., soc_min read-only guard)
// without consuming write budget.
func (g *Guard) RecordRejection(reason string) {
	g.mu.Lock()
	g.lastWriteResult = reason
	g.mu.Unlock()
}

// Writes24h returns the number of API mode writes executed in the rolling last 24 hours.
func (g *Guard) Writes24h() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(g.now())
	return len(g.writeTimestamps)
}

// LastWriteResult returns the latest write outcome string.
func (g *Guard) LastWriteResult() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastWriteResult
}

func (g *Guard) pruneLocked(now time.Time) {
	cutoff := now.Add(-24 * time.Hour)
	keep := g.writeTimestamps[:0]
	for _, ts := range g.writeTimestamps {
		if ts.After(cutoff) {
			keep = append(keep, ts)
		}
	}
	g.writeTimestamps = keep
}
