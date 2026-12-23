package reconciler

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	defaultRetryInterval       = 5 * time.Second
	defaultFailureGracePeriod  = 50 * time.Millisecond
	defaultFailureRestartDelay = 5 * time.Second
	defaultStopTimeout         = 10 * time.Second
)

var (
	retryInterval       = defaultRetryInterval
	failureGracePeriod  = defaultFailureGracePeriod
	failureRestartDelay = defaultFailureRestartDelay
	stopTimeout         = defaultStopTimeout
)

type ConfigItem interface {
	// ParentEqual compares the receiver's configuration to the passed-in previous
	// configuration and reports whether this item's own level is unchanged,
	// ignoring anything that belongs to its children.
	ParentEqual(ConfigItem) bool
	// Start starts the component represented by the configuration item.
	// If startup fails, Start must stop any work it started and return the error.
	// If startup succeeds, Start must return the running instance promptly; the
	// component then runs until ctx is cancelled, after which the component's
	// cleanup must complete and call done exactly once.
	Start(context.Context, *RunningItem, func()) (any, error)
	Children() map[string]ConfigItem
	Type() string
}

// EqualOf compares a new typed configuration with an old ConfigItem using
// reflect.DeepEqual. It returns false if old is not of type T.
func EqualOf[T any](old ConfigItem, cur T) bool {
	prev, ok := old.(T)
	return ok && reflect.DeepEqual(prev, cur)
}

// Component implements ConfigItem using typed configuration and instance values.
// A nil Equal function uses reflect.DeepEqual.
type Component[C, I any] struct {
	Config     C
	TypeName   string
	Equal      func(old, cur C) bool
	StartFn    func(ctx context.Context, ri *RunningItem, done func()) (I, error)
	ChildrenFn func(C) map[string]ConfigItem
}

func (c Component[C, I]) ParentEqual(old ConfigItem) bool {
	var prev C
	switch v := old.(type) {
	case Component[C, I]:
		prev = v.Config
	case *Component[C, I]:
		if v == nil {
			return false
		}
		prev = v.Config
	default:
		return false
	}
	if c.Equal != nil {
		return c.Equal(prev, c.Config)
	}
	return reflect.DeepEqual(prev, c.Config)
}

func (c Component[C, I]) Start(ctx context.Context, ri *RunningItem, done func()) (any, error) {
	if c.StartFn == nil {
		return nil, fmt.Errorf("component %T has no start function", c.Config)
	}
	inst, err := c.StartFn(ctx, ri, done)
	if err != nil {
		return nil, err
	}
	return inst, nil
}

func (c Component[C, I]) Children() map[string]ConfigItem {
	if c.ChildrenFn == nil {
		return nil
	}
	return c.ChildrenFn(c.Config)
}

func (c Component[C, I]) Type() string {
	if c.TypeName == "" {
		return fmt.Sprintf("%T", c.Config)
	}
	return c.TypeName
}

type RunningItem struct {
	isFake bool
	name   string
	parent *RunningItem

	opMu *sync.Mutex

	mu            sync.Mutex
	config        ConfigItem
	ctx           context.Context
	cancel        context.CancelFunc
	attemptCancel context.CancelFunc
	status        error
	instance      any
	children      map[string]*RunningItem
	doneChan      chan struct{}
	workerDone    chan struct{}
	started       bool
	generation    uint64
}

func NewRootRunningItem(ctx context.Context, name string) *RunningItem {
	if ctx == nil {
		ctx = context.Background()
	}
	return &RunningItem{
		name: name,
		parent: &RunningItem{
			isFake: true,
			ctx:    ctx,
		},
		opMu:     &sync.Mutex{},
		children: make(map[string]*RunningItem),
	}
}

func NewRunningItem(name string, parent *RunningItem) *RunningItem {
	opMu := &sync.Mutex{}
	if parent != nil && parent.opMu != nil {
		opMu = parent.opMu
	}
	return &RunningItem{
		name:     name,
		parent:   parent,
		opMu:     opMu,
		children: make(map[string]*RunningItem),
	}
}

// InstanceOf returns the running instance of ri as T.
func InstanceOf[T any](ri *RunningItem) (T, bool) {
	var zero T
	if ri == nil {
		return zero, false
	}
	v := ri.Instance()
	if v == nil {
		return zero, false
	}
	t, ok := v.(T)
	if !ok {
		return zero, false
	}
	return t, true
}

func (ri *RunningItem) Reconcile(ci ConfigItem) {
	ri.opMu.Lock()
	defer ri.opMu.Unlock()
	ri.reconcileLocked(ci)
}

func (ri *RunningItem) reconcileLocked(ci ConfigItem) {
	ri.mu.Lock()
	oldConfig := ri.config
	ri.mu.Unlock()

	if oldConfig == nil || !ci.ParentEqual(oldConfig) {
		ri.stopLocked()
		ri.startFreshLocked(ci)
		return
	}

	ri.mu.Lock()
	ri.config = ci
	started := ri.started
	ri.mu.Unlock()
	if started {
		ri.reconcileChildrenLocked(ci)
	}
}

func (ri *RunningItem) startFreshLocked(ci ConfigItem) {
	parentCtx := ri.parentContext()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)

	ri.mu.Lock()
	ri.config = ci
	ri.ctx = ctx
	ri.cancel = cancel
	ri.generation++
	gen := ri.generation
	ri.started = false
	ri.instance = nil
	ri.doneChan = nil
	ri.workerDone = nil
	ri.attemptCancel = nil
	ri.mu.Unlock()

	if ri.launchStartLocked(ci, ctx, gen) {
		ri.reconcileChildrenLocked(ci)
	}
}

func (ri *RunningItem) launchStartLocked(ci ConfigItem, ctx context.Context, gen uint64) bool {
	workerDone := make(chan struct{})
	startedSignal := make(chan struct{})
	ri.mu.Lock()
	ri.workerDone = workerDone
	ri.mu.Unlock()

	go func() {
		defer close(workerDone)
		myType := ci.Type()
		firstAttempt := true
		for {
			attemptDone := make(chan struct{})
			var closeDone sync.Once
			done := func() { closeDone.Do(func() { close(attemptDone) }) }
			attemptCtx, attemptCancel := context.WithCancel(ctx)

			childInstance, err := ci.Start(attemptCtx, ri, done)

			ri.mu.Lock()
			if ri.generation != gen {
				ri.mu.Unlock()
				attemptCancel()
				if firstAttempt {
					close(startedSignal)
				}
				return
			}
			if err == nil {
				ri.ctx = attemptCtx
				ri.attemptCancel = attemptCancel
				ri.instance = childInstance
				ri.status = nil
				ri.started = true
				ri.doneChan = attemptDone
				ri.mu.Unlock()
				log.Infof("Started %s %s", myType, ri.QualifiedName())
				if firstAttempt {
					close(startedSignal)
					return
				}
				go ri.onStarted(gen)
				return
			}
			ri.instance = nil
			ri.status = err
			ri.started = false
			ri.mu.Unlock()
			attemptCancel()
			log.Warnf("Failed to start %s %s: %s", myType, ri.QualifiedName(), err)
			if firstAttempt {
				firstAttempt = false
				close(startedSignal)
			}

			timer := time.NewTimer(retryInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()

	<-startedSignal
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.started && ri.generation == gen
}

func (ri *RunningItem) onStarted(gen uint64) {
	ri.opMu.Lock()
	defer ri.opMu.Unlock()

	ri.mu.Lock()
	if ri.generation != gen || !ri.started || (ri.ctx != nil && ri.ctx.Err() != nil) {
		ri.mu.Unlock()
		return
	}
	ci := ri.config
	ri.mu.Unlock()

	if ci != nil {
		ri.reconcileChildrenLocked(ci)
	}
}

func (ri *RunningItem) reconcileChildrenLocked(ci ConfigItem) {
	ciChildren := ci.Children()

	ri.mu.Lock()
	existing := make(map[string]*RunningItem, len(ri.children))
	for name, child := range ri.children {
		existing[name] = child
	}
	ri.mu.Unlock()

	for name, cci := range ciChildren {
		cri, ok := existing[name]
		if !ok {
			cri = NewRunningItem(name, ri)
			ri.mu.Lock()
			ri.children[name] = cri
			ri.mu.Unlock()
		}
		cri.reconcileLocked(cci)
	}

	for name, rci := range existing {
		if _, ok := ciChildren[name]; ok {
			continue
		}
		log.Infof("Removing %s %s", rci.configType(), rci.QualifiedName())
		rci.stopLocked()
		ri.mu.Lock()
		if ri.children[name] == rci {
			delete(ri.children, name)
		}
		ri.mu.Unlock()
	}
}

func (ri *RunningItem) stopLocked() {
	ri.mu.Lock()
	ri.generation++
	cancel := ri.cancel
	attemptCancel := ri.attemptCancel
	doneCh := ri.doneChan
	workerCh := ri.workerDone
	config := ri.config
	children := make([]*RunningItem, 0, len(ri.children))
	for _, child := range ri.children {
		children = append(children, child)
	}
	ri.cancel = nil
	ri.attemptCancel = nil
	ri.doneChan = nil
	ri.workerDone = nil
	ri.started = false
	ri.instance = nil
	ri.mu.Unlock()

	if cancel != nil {
		if config != nil {
			log.Infof("Stopping %s %s", config.Type(), ri.QualifiedName())
		}
		cancel()
	}
	if attemptCancel != nil {
		attemptCancel()
	}
	for _, child := range children {
		child.stopLocked()
	}
	ri.waitStopped(doneCh, workerCh)

	ri.mu.Lock()
	ri.children = make(map[string]*RunningItem)
	ri.mu.Unlock()
}

func (ri *RunningItem) waitStopped(doneCh, workerCh <-chan struct{}) {
	name := ri.QualifiedName()
	wait := func(ch <-chan struct{}, what string) {
		if ch == nil {
			return
		}
		t := time.NewTimer(stopTimeout)
		select {
		case <-ch:
			t.Stop()
			return
		case <-t.C:
			log.Warnf("%s is taking a long time to stop", what)
		}
		<-ch
	}
	wait(doneCh, name)
	wait(workerCh, name+" start worker")
}

func (ri *RunningItem) parentContext() context.Context {
	if ri.parent == nil {
		return context.Background()
	}
	return ri.parent.Context()
}

func (ri *RunningItem) isAttachedLocked() bool {
	p := ri.parent
	if p == nil || p.isFake {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.children[ri.name] == ri
}

func (ri *RunningItem) configType() string {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	if ri.config == nil {
		return "unknown"
	}
	return ri.config.Type()
}

func (ri *RunningItem) Status() error {
	ri.mu.Lock()
	err := ri.status
	children := make(map[string]*RunningItem, len(ri.children))
	for name, child := range ri.children {
		children[name] = child
	}
	ri.mu.Unlock()
	if err != nil {
		return err
	}

	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if cErr := children[name].Status(); cErr != nil {
			return fmt.Errorf("%s: %w", name, cErr)
		}
	}
	return nil
}

func (ri *RunningItem) SetFailed(err error) {
	ri.mu.Lock()
	ri.status = err
	gen := ri.generation
	ri.mu.Unlock()

	go func() {
		timer := time.NewTimer(failureGracePeriod)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ri.parentContext().Done():
			return
		}

		ri.opMu.Lock()
		ri.mu.Lock()
		if ri.generation != gen {
			ri.mu.Unlock()
			ri.opMu.Unlock()
			return
		}
		ri.mu.Unlock()
		if !ri.isAttachedLocked() || ri.parentContext().Err() != nil {
			ri.opMu.Unlock()
			return
		}

		ri.stopLocked()
		ri.mu.Lock()
		stoppedGen := ri.generation
		ri.mu.Unlock()
		ri.opMu.Unlock()

		restartTimer := time.NewTimer(failureRestartDelay)
		select {
		case <-restartTimer.C:
		case <-ri.parentContext().Done():
			restartTimer.Stop()
			return
		}

		ri.opMu.Lock()
		defer ri.opMu.Unlock()

		ri.mu.Lock()
		if ri.generation != stoppedGen || ri.started {
			ri.mu.Unlock()
			return
		}
		ri.mu.Unlock()
		if !ri.isAttachedLocked() || ri.parentContext().Err() != nil {
			return
		}
		ri.mu.Lock()
		ci := ri.config
		ri.mu.Unlock()
		if ci == nil {
			return
		}
		ri.startFreshLocked(ci)
	}()
}

func (ri *RunningItem) Instance() any {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.instance
}

func (ri *RunningItem) Config() ConfigItem {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.config
}

func (ri *RunningItem) Name() string {
	return ri.name
}

func (ri *RunningItem) QualifiedName() string {
	name := ri.name
	rp := ri.parent
	for rp != nil && !rp.isFake {
		name = rp.name + "." + name
		rp = rp.parent
	}
	return name
}

func (ri *RunningItem) Parent() *RunningItem {
	p := ri.parent
	if p == nil || p.isFake {
		return nil
	}
	return p
}

func (ri *RunningItem) Children() map[string]*RunningItem {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	ret := make(map[string]*RunningItem, len(ri.children))
	for k, v := range ri.children {
		ret[k] = v
	}
	return ret
}

func (ri *RunningItem) Context() context.Context {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	return ri.ctx
}
