package main

import (
	"testing"
	"time"
)

func TestUsageRollingRetentionCutoff(t *testing.T) {
	now := time.Date(2026, 9, 20, 18, 30, 45, 123, beijingLocation)
	cutoff, ok := usageRollingRetentionCutoff(now, 30)
	if !ok {
		t.Fatal("30-day retention should be enabled")
	}
	want := time.Date(2026, 8, 21, 18, 30, 45, 122, beijingLocation)
	if !cutoff.Equal(want) {
		t.Fatalf("cutoff=%s, want=%s", cutoff.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func TestUsageRollingRetentionCutoffDisabled(t *testing.T) {
	if cutoff, ok := usageRollingRetentionCutoff(nowInBeijing(), 0); ok || !cutoff.IsZero() {
		t.Fatalf("zero-day retention must disable deletion: cutoff=%v enabled=%v", cutoff, ok)
	}
}
