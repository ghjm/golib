package reconciler

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghjm/golib/pkg/expector"
	"go.uber.org/goleak"
)

type Config struct {
	MainCfg string
	SubCfg  map[string]Config
}

type expKey struct{}

func eventsFrom(ctx context.Context) *expector.Expector[string] {
	return ctx.Value(expKey{}).(*expector.Expector[string])
}

func (c Config) ParentEqual(item ConfigItem) bool {
	return EqualOf(item, c)
}

func (c Config) Start(ctx context.Context, _ *RunningItem, done func()) (any, error) {
	events := eventsFrom(ctx)
	events.Produce(fmt.Sprintf("started %s", c.MainCfg))
	go func() {
		<-ctx.Done()
		events.Produce(fmt.Sprintf("stopped %s", c.MainCfg))
		done()
	}()
	return nil, nil
}

func (c Config) Children() map[string]ConfigItem {
	ci := make(map[string]ConfigItem)
	for n, v := range c.SubCfg {
		ci[n] = v
	}
	return ci
}

func (c Config) Type() string {
	return "test"
}

var config1 = Config{
	MainCfg: "main 1",
	SubCfg: map[string]Config{
		"A": {MainCfg: "A1"},
		"B": {MainCfg: "B1"},
		"C": {MainCfg: "C1"},
	},
}

var config2 = Config{
	MainCfg: "main 2",
	SubCfg: map[string]Config{
		"A": {MainCfg: "A1"},
		"B": {MainCfg: "B1"},
		"C": {MainCfg: "C1"},
	},
}

var config3 = Config{
	MainCfg: "main 2",
	SubCfg: map[string]Config{
		"A": {MainCfg: "A1"},
		"B": {MainCfg: "B2"},
		"C": {MainCfg: "C1"},
	},
}

func TestComponents(t *testing.T) {
	defer goleak.VerifyNone(t)
	mainCtx, mainCancel := context.WithTimeout(context.Background(), time.Second)
	defer mainCancel()
	exp := expector.NewExpector[string](mainCtx)
	baseCtx, testCancel := context.WithCancel(mainCtx)
	testCtx := context.WithValue(baseCtx, expKey{}, exp)
	exp.Expect("started main 1")
	exp.Expect("started A1")
	exp.Expect("started B1")
	exp.Expect("started C1")
	main := NewRootRunningItem(testCtx, "test")
	main.Reconcile(config1)
	exp.WaitClear()
	exp.Expect("stopped main 1")
	exp.Expect("stopped A1")
	exp.Expect("stopped B1")
	exp.Expect("stopped C1")
	exp.Expect("started main 2")
	exp.Expect("started A1")
	exp.Expect("started B1")
	exp.Expect("started C1")
	main.Reconcile(config2)
	exp.WaitClear()
	exp.Expect("stopped B1")
	exp.Expect("started B2")
	main.Reconcile(config3)
	exp.WaitClear()
	exp.Expect("stopped main 2")
	exp.Expect("stopped A1")
	exp.Expect("stopped B2")
	exp.Expect("stopped C1")
	testCancel()
	exp.WaitClear()
	if mainCtx.Err() != nil {
		t.Fatal(mainCtx.Err())
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestParentFailureDelaysChildren(t *testing.T) {
	defer goleak.VerifyNone(t)
	oldRetry := retryInterval
	retryInterval = 10 * time.Millisecond
	defer func() { retryInterval = oldRetry }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var attempts atomic.Int32
	var childStarts atomic.Int32
	parentStopped := make(chan struct{}, 1)
	childStopped := make(chan struct{}, 1)

	parent := Component[string, int]{
		Config:   "parent",
		TypeName: "parent",
		StartFn: func(ctx context.Context, ri *RunningItem, done func()) (int, error) {
			if attempts.Add(1) == 1 {
				return 0, errors.New("boom")
			}
			go func() {
				<-ctx.Done()
				done()
				parentStopped <- struct{}{}
			}()
			return 42, nil
		},
		ChildrenFn: func(string) map[string]ConfigItem {
			return map[string]ConfigItem{
				"child": Component[string, int]{
					Config:   "child",
					TypeName: "child",
					StartFn: func(ctx context.Context, ri *RunningItem, done func()) (int, error) {
						if inst, ok := InstanceOf[int](ri.Parent()); !ok || inst != 42 {
							return 0, fmt.Errorf("parent instance unavailable: %v %v", inst, ok)
						}
						childStarts.Add(1)
						go func() {
							<-ctx.Done()
							done()
							childStopped <- struct{}{}
						}()
						return 1, nil
					},
				},
			}
		},
	}

	root := NewRootRunningItem(ctx, "root")
	root.Reconcile(parent)
	if root.Status() == nil {
		t.Fatal("expected initial start error")
	}
	if childStarts.Load() != 0 {
		t.Fatal("child started before parent")
	}
	waitFor(t, "parent retry and child start", func() bool {
		return childStarts.Load() == 1 && root.Status() == nil
	})
	if inst, ok := InstanceOf[int](root); !ok || inst != 42 {
		t.Fatalf("unexpected root instance: %v %v", inst, ok)
	}

	cancel()
	select {
	case <-parentStopped:
	case <-time.After(time.Second):
		t.Fatal("parent did not stop")
	}
	select {
	case <-childStopped:
	case <-time.After(time.Second):
		t.Fatal("child did not stop")
	}
}

func TestSetFailedRestarts(t *testing.T) {
	defer goleak.VerifyNone(t)
	oldGrace := failureGracePeriod
	oldDelay := failureRestartDelay
	failureGracePeriod = time.Millisecond
	failureRestartDelay = time.Millisecond
	defer func() {
		failureGracePeriod = oldGrace
		failureRestartDelay = oldDelay
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var starts atomic.Int32
	var stopped atomic.Int32
	comp := Component[string, int]{
		Config:   "x",
		TypeName: "x",
		StartFn: func(ctx context.Context, ri *RunningItem, done func()) (int, error) {
			n := starts.Add(1)
			go func() {
				<-ctx.Done()
				stopped.Add(1)
				done()
			}()
			return int(n), nil
		},
	}

	root := NewRootRunningItem(ctx, "root")
	root.Reconcile(comp)
	if starts.Load() != 1 {
		t.Fatalf("starts = %d", starts.Load())
	}
	root.SetFailed(errors.New("failed"))
	waitFor(t, "restart", func() bool {
		return starts.Load() == 2 && stopped.Load() == 1 && root.Status() == nil
	})
	if inst, ok := InstanceOf[int](root); !ok || inst != 2 {
		t.Fatalf("unexpected instance: %v %v", inst, ok)
	}
	cancel()
	waitFor(t, "final stop", func() bool { return stopped.Load() == 2 })
}

func TestRemovedChildStopsBeforeReconcileReturns(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stopped atomic.Int32
	rootStopped := make(chan struct{}, 1)
	child := Component[string, int]{
		Config:   "child",
		TypeName: "child",
		StartFn: func(ctx context.Context, ri *RunningItem, done func()) (int, error) {
			go func() {
				<-ctx.Done()
				stopped.Add(1)
				done()
			}()
			return 1, nil
		},
	}
	makeParent := func(includeChild bool) ConfigItem {
		return Component[string, any]{
			Config:   "parent",
			TypeName: "parent",
			StartFn: func(ctx context.Context, ri *RunningItem, done func()) (any, error) {
				go func() {
					<-ctx.Done()
					done()
					rootStopped <- struct{}{}
				}()
				return nil, nil
			},
			ChildrenFn: func(string) map[string]ConfigItem {
				if includeChild {
					return map[string]ConfigItem{"c": child}
				}
				return nil
			},
		}
	}

	root := NewRootRunningItem(ctx, "root")
	root.Reconcile(makeParent(true))
	if stopped.Load() != 0 {
		t.Fatalf("stopped = %d", stopped.Load())
	}
	root.Reconcile(makeParent(false))
	if stopped.Load() != 1 {
		t.Fatalf("child was not stopped before Reconcile returned: stopped = %d", stopped.Load())
	}
	cancel()
	select {
	case <-rootStopped:
	case <-time.After(time.Second):
		t.Fatal("root did not stop")
	}
}

func TestPointerComponentEquality(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var starts atomic.Int32
	stopped := make(chan struct{}, 1)
	comp := &Component[string, int]{
		Config:   "x",
		TypeName: "x",
		StartFn: func(ctx context.Context, ri *RunningItem, done func()) (int, error) {
			starts.Add(1)
			go func() {
				<-ctx.Done()
				done()
				stopped <- struct{}{}
			}()
			return 1, nil
		},
	}

	root := NewRootRunningItem(ctx, "root")
	root.Reconcile(comp)
	root.Reconcile(comp)
	root.Reconcile(*comp)
	if starts.Load() != 1 {
		t.Fatalf("starts = %d", starts.Load())
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("component did not stop")
	}
}

func TestStopWaitsBeyondTimeout(t *testing.T) {
	defer goleak.VerifyNone(t)
	oldStop := stopTimeout
	stopTimeout = 5 * time.Millisecond
	defer func() { stopTimeout = oldStop }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var starts atomic.Int32
	oldCanceled := make(chan struct{})
	releaseOld := make(chan struct{})
	secondStopped := make(chan struct{}, 1)
	start := func(ctx context.Context, ri *RunningItem, done func()) (int, error) {
		n := starts.Add(1)
		go func() {
			<-ctx.Done()
			if n == 1 {
				close(oldCanceled)
				<-releaseOld
			}
			done()
			if n == 2 {
				secondStopped <- struct{}{}
			}
		}()
		return int(n), nil
	}
	comp1 := Component[string, int]{Config: "one", TypeName: "one", StartFn: start}
	comp2 := Component[string, int]{Config: "two", TypeName: "two", StartFn: start}

	root := NewRootRunningItem(ctx, "root")
	root.Reconcile(comp1)
	reconcileDone := make(chan struct{})
	go func() {
		root.Reconcile(comp2)
		close(reconcileDone)
	}()
	select {
	case <-oldCanceled:
	case <-time.After(time.Second):
		t.Fatal("old component was not cancelled")
	}
	select {
	case <-reconcileDone:
		t.Fatal("replacement started before old component finished cleanup")
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseOld)
	select {
	case <-reconcileDone:
	case <-time.After(time.Second):
		t.Fatal("reconcile did not finish")
	}
	if starts.Load() != 2 {
		t.Fatalf("starts = %d", starts.Load())
	}
	cancel()
	select {
	case <-secondStopped:
	case <-time.After(time.Second):
		t.Fatal("replacement did not stop")
	}
}

func TestConcurrentAccess(t *testing.T) {
	defer goleak.VerifyNone(t)
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exp := expector.NewExpector[string](baseCtx)
	ctx := context.WithValue(baseCtx, expKey{}, exp)
	comp := Config{MainCfg: "main", SubCfg: map[string]Config{"A": {MainCfg: "A"}}}
	root := NewRootRunningItem(ctx, "root")

	exp.Expect("started main")
	exp.Expect("started A")
	root.Reconcile(comp)
	exp.WaitClear()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_ = root.Config()
			_ = root.Context()
			_ = root.Status()
			_ = root.Children()
		}
	}()
	for i := 0; i < 20; i++ {
		root.Reconcile(Config{MainCfg: "main", SubCfg: map[string]Config{"A": {MainCfg: "A"}}})
	}
	<-done

	exp.Expect("stopped main")
	exp.Expect("stopped A")
	cancel()
	exp.WaitClear()
}
