package guard

import (
	"testing"
	"time"

	"github.com/0Bu/solarbank-bot/internal/solix"
)

func TestGuardAllowlistAndIdempotency(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	g := New(30*time.Second, 40, func() time.Time { return now })

	// Unknown current state must be rejected.
	d := g.Evaluate(false, solix.UsageModeUnknown, solix.UsageModeManual, 1)
	if d.Allowed || d.Reason != "rejected:state_unknown" {
		t.Fatalf("unknown state decision = %+v, want rejected:state_unknown", d)
	}

	// Disallowed modes must be rejected.
	for _, m := range []solix.UsageMode{solix.UsageModeBackup, solix.UsageModeSmart, solix.UsageModeTimeSlot, solix.UsageModeUnknown} {
		d = g.Evaluate(true, solix.UsageModeSmartMeter, m, 1)
		if d.Allowed || d.Reason != "rejected:disallowed_mode" {
			t.Errorf("mode %q decision = %+v, want rejected:disallowed_mode", m, d)
		}
	}

	// Idempotent write must be no-op without consuming budget.
	d = g.Evaluate(true, solix.UsageModeSmartMeter, solix.UsageModeSmartMeter, 1)
	if d.Allowed || !d.NoOp || d.Reason != "noop:already_smartmeter" {
		t.Fatalf("idempotent decision = %+v, want noop:already_smartmeter", d)
	}
	if g.Writes24h() != 0 {
		t.Errorf("Writes24h() = %d, want 0", g.Writes24h())
	}
}

func TestGuardCooldownAndRolling24hCap(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	g := New(30*time.Second, 3, func() time.Time { return now })

	// 1st write allowed.
	if d := g.Evaluate(true, solix.UsageModeSmartMeter, solix.UsageModeManual, 1); !d.Allowed {
		t.Fatalf("1st write should be allowed, got %+v", d)
	}
	g.RecordWrites(1, "ok:manual")
	if g.Writes24h() != 1 || g.LastWriteResult() != "ok:manual" {
		t.Fatalf("unexpected state after 1st write: count=%d res=%q", g.Writes24h(), g.LastWriteResult())
	}

	// Within cooldown (29s) -> rejected.
	now = now.Add(29 * time.Second)
	if d := g.Evaluate(true, solix.UsageModeManual, solix.UsageModeSmartMeter, 1); d.Allowed || d.Reason != "rejected:cooldown" {
		t.Fatalf("within cooldown decision = %+v, want rejected:cooldown", d)
	}

	// Exactly at cooldown boundary (30s) -> allowed.
	now = now.Add(1 * time.Second)
	// Backup deactivation + switch needs 2 writes -> 1 + 2 = 3 <= cap(3) -> allowed!
	if d := g.Evaluate(true, solix.UsageModeBackup, solix.UsageModeManual, 2); !d.Allowed {
		t.Fatalf("2-step write fitting cap should be allowed, got %+v", d)
	}
	g.RecordWrites(2, "ok:manual")
	if g.Writes24h() != 3 {
		t.Fatalf("Writes24h() = %d, want 3", g.Writes24h())
	}

	// Next write after cooldown exceeds cap(3) -> rejected:cap_24h.
	now = now.Add(time.Minute)
	if d := g.Evaluate(true, solix.UsageModeManual, solix.UsageModeSmartMeter, 1); d.Allowed || d.Reason != "rejected:cap_24h" {
		t.Fatalf("cap exceeded decision = %+v, want rejected:cap_24h", d)
	}

	// Advance past 24h from first write -> 1 slot frees up (writes=2), 1-step allowed, 2-step rejected.
	now = time.Date(2026, 5, 2, 12, 0, 1, 0, time.UTC)
	if g.Writes24h() != 2 {
		t.Fatalf("after 24h+1s Writes24h() = %d, want 2", g.Writes24h())
	}
	if d := g.Evaluate(true, solix.UsageModeBackup, solix.UsageModeManual, 2); d.Allowed || d.Reason != "rejected:cap_24h" {
		t.Fatalf("2-step write exceeding remaining 1 slot = %+v, want rejected:cap_24h", d)
	}
	if d := g.Evaluate(true, solix.UsageModeManual, solix.UsageModeSmartMeter, 1); !d.Allowed {
		t.Fatalf("1-step write after 24h rolloff should be allowed, got %+v", d)
	}
}
