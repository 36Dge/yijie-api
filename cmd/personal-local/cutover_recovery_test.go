package main

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// Stop and resume at normal operator checkpoints, before the source is sealed.
func TestCutoverWaitAndConcurrentReceipts(t *testing.T) {
	dir := t.TempDir()
	stamp := cutoverStamp{Run: uuid.New(), User: uuid.New(), Tenant: uuid.New(), Manifest: "local-test"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForSourceRetirement(ctx, dir, stamp); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a normally stopped waiter, got %v", err)
	}
	if err := recordOnce(dir, "staged.json", stamp); err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	for range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			if err := recordOnce(dir, "source-retired.json", map[string]any{"run": stamp.Run, "retired": true}); err != nil {
				t.Error(err)
			}
		}()
	}
	writers.Wait()
	if err := waitForSourceRetirement(context.Background(), dir, stamp); err != nil {
		t.Fatal(err)
	}
}
