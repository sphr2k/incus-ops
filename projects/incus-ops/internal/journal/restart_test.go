package journal

import (
	"errors"
	"testing"
	"time"
)

func TestCrashRestartBackoffAndOptOut(t *testing.T) {
	start := time.Unix(1000, 0)
	var entry Entry
	if err := admitStart(&entry, start, true); err != nil {
		t.Fatal(err)
	}
	for i, delay := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute} {
		if err := admitStart(&entry, start.Add(delay-time.Millisecond), true); !errors.Is(err, ErrRestartBackoff) {
			t.Fatalf("attempt %d allowed before %s: %v", i, delay, err)
		}
		start = start.Add(delay)
		if err := admitStart(&entry, start, true); err != nil {
			t.Fatal(err)
		}
	}
	start = start.Add(2 * time.Minute)
	if err := admitStart(&entry, start, true); err != nil || entry.StartAttempts != 1 {
		t.Fatalf("quiet window did not reset backoff: %v", err)
	}
	recordPower(&entry, true)
	if err := admitStart(&entry, start.Add(time.Minute), false); !errors.Is(err, ErrRestartDisabled) {
		t.Fatalf("opt-out allowed another start: %v", err)
	}
	recordPower(&entry, false)
	if err := admitStart(&entry, start, false); err != nil {
		t.Fatalf("explicit stop did not rearm one-shot start: %v", err)
	}
}

func TestCrashRestartBackoffAfterClockMovesBackwards(t *testing.T) {
	now := time.Unix(1000, 0)
	entry := Entry{LastStart: now.Add(time.Minute), StartAttempts: 2}

	if err := admitStart(&entry, now, true); err != nil {
		t.Fatalf("first start with corrected wall time: %v", err)
	}
	if err := admitStart(&entry, now.Add(3*time.Second), true); !errors.Is(err, ErrRestartBackoff) {
		t.Fatalf("clock correction dropped the previous retry delay: %v", err)
	}
	if err := admitStart(&entry, now.Add(4*time.Second), true); err != nil {
		t.Fatalf("retry remained blocked after the delay: %v", err)
	}
}
