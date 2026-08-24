package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunOncePreventsOverlappingJobs(t *testing.T) {
	var active int32
	var maxActive int32
	var calls int32
	started := make(chan struct{})
	release := make(chan struct{})
	job := func(context.Context) error {
		current := atomic.AddInt32(&active, 1)
		for {
			previous := atomic.LoadInt32(&maxActive)
			if current <= previous || atomic.CompareAndSwapInt32(&maxActive, previous, current) {
				break
			}
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			started <- struct{}{}
		}
		<-release
		atomic.AddInt32(&active, -1)
		return nil
	}

	scheduler := &Scheduler{Job: job}
	var waitGroup sync.WaitGroup
	waitGroup.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer waitGroup.Done()
			if err := scheduler.RunOnce(context.Background()); err != nil {
				t.Errorf("RunOnce() error = %v", err)
			}
		}()
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first job did not start")
	}
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&maxActive); got != 1 {
		t.Fatalf("maximum active jobs = %d, want 1", got)
	}
	close(release)
	waitGroup.Wait()
}

func TestRunStopsCleanlyOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int32
	scheduler := &Scheduler{
		Interval: time.Millisecond,
		Job: func(context.Context) error {
			if atomic.AddInt32(&calls, 1) >= 2 {
				cancel()
			}
			return nil
		},
	}
	if err := scheduler.Run(ctx); err != nil {
		t.Fatalf("Run() error = %v, want clean cancellation", err)
	}
	if got := atomic.LoadInt32(&calls); got < 2 {
		t.Fatalf("job call count = %d, want initial run plus scheduled run", got)
	}
}
