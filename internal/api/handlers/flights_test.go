package handlers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlightCancelsOnlyAfterLastCaller(t *testing.T) {
	var g flightGroup
	started := make(chan struct{})
	stopped := make(chan struct{})
	var starts atomic.Int32
	work := func(ctx context.Context) (any, error) {
		starts.Add(1)
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	first, cancelFirst := context.WithCancel(context.Background())
	second, cancelSecond := context.WithCancel(context.Background())
	done := make(chan error, 2)
	go func() { _, err := g.Do(first, "key", work); done <- err }()
	<-started
	go func() { _, err := g.Do(second, "key", work); done <- err }()
	deadline := time.After(time.Second)
	for {
		g.mu.Lock()
		n := g.calls["key"].waiters
		g.mu.Unlock()
		if n == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("second caller did not join")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancelFirst()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-stopped:
		t.Fatal("work canceled while a caller remains")
	default:
	}
	cancelSecond()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("work not canceled")
	}
	if starts.Load() != 1 {
		t.Fatalf("started %d times", starts.Load())
	}
}
