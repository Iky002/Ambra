package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestTriggerBySystemEvent(t *testing.T) {
	mgr := New(nil)

	var wakeCount atomic.Int32
	var otherCount atomic.Int32
	var disabledCount atomic.Int32
	wakeDone := make(chan struct{}, 2)

	mgr.Register(TaskDefinition{
		ID:       "wake-task",
		Name:     "Wake Task",
		Category: "Maintenance",
		Triggers: []TaskTriggerInfo{
			{Type: "SystemEventTrigger", SystemEvent: "WakeFromSleep"},
		},
		Run: func(ctx context.Context, report func(float64)) error {
			report(100)
			wakeCount.Add(1)
			wakeDone <- struct{}{}
			return nil
		},
	})

	mgr.Register(TaskDefinition{
		ID:       "network-task",
		Name:     "Network Task",
		Category: "Maintenance",
		Triggers: []TaskTriggerInfo{
			{Type: "SystemEventTrigger", SystemEvent: "NetworkChange"},
		},
		Run: func(ctx context.Context, _ func(float64)) error {
			otherCount.Add(1)
			return nil
		},
	})

	mgr.Register(TaskDefinition{
		ID:       "disabled-task",
		Name:     "Disabled Task",
		Category: "Maintenance",
		Triggers: []TaskTriggerInfo{},
		Run: func(ctx context.Context, _ func(float64)) error {
			disabledCount.Add(1)
			return nil
		},
	})

	// Empty event name triggers nothing
	if got := mgr.TriggerBySystemEvent("   "); got != 0 {
		t.Fatalf("expected 0 for blank event name, got %d", got)
	}

	// Unmatched event name triggers nothing
	if got := mgr.TriggerBySystemEvent("DiskMounted"); got != 0 {
		t.Fatalf("expected 0 for unmatched event, got %d", got)
	}

	// Case-insensitive match triggers only the matching enabled task asynchronously
	if got := mgr.TriggerBySystemEvent("wakefromsleep"); got != 1 {
		t.Fatalf("expected 1 triggered task for wakefromsleep, got %d", got)
	}

	select {
	case <-wakeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SystemEventTrigger task to run")
	}
	mgr.Wait("wake-task")

	if wakeCount.Load() != 1 {
		t.Fatalf("expected wake-task to run once, got %d", wakeCount.Load())
	}
	if otherCount.Load() != 0 {
		t.Fatalf("expected network-task not to run, got %d", otherCount.Load())
	}
	if disabledCount.Load() != 0 {
		t.Fatalf("expected disabled-task not to run, got %d", disabledCount.Load())
	}
}
