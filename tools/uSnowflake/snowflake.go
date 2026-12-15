package uSnowflake

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"
)

// Window is an exclusive timestamp reservation in a durable coordination domain.
type Window struct {
	Node, Start, End int64
	ValidFor         time.Duration
}
type Reservation interface {
	Reserve(context.Context) (Window, error)
	Close(context.Context) error
}

// Renewer separates ownership renewal from allocating a new timestamp range.
// Providers without Renew remain compatible and refresh via Reserve.
type Renewer interface {
	Renew(context.Context) (time.Duration, error)
}

type WindowProvider interface {
	Acquire(context.Context, string, string) (Reservation, error)
}

var ErrUnavailable = errors.New("snowflake: generator unavailable or lease lost")

// ErrTemporary marks transport or admission failures. An owner rejection,
// invalid window or an unknown error must not be wrapped with this sentinel.
var ErrTemporary = errors.New("snowflake: coordinator temporarily unavailable")

// leaseGate serializes issuance and coordinator updates. Waiters can abandon
// the queue without starting a goroutine or canceling the current owner.
// Its zero value is usable, like the mutex it replaces.
type leaseGate struct {
	once sync.Once
	held chan struct{}
}

func (m *leaseGate) lock(ctx context.Context, stop <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.once.Do(func() { m.held = make(chan struct{}, 1) })
	// Avoid enrolling an uncontended call in the context's cancellation tree.
	select {
	case m.held <- struct{}{}:
		return nil
	default:
	}
	select {
	case m.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-stop:
		return ErrUnavailable
	}
}

func (m *leaseGate) Lock()   { _ = m.lock(context.Background(), nil) }
func (m *leaseGate) Unlock() { <-m.held }

type Generator struct {
	wake           chan struct{}
	paused         bool
	stop, done     chan struct{}
	stopOnce       sync.Once
	mu             leaseGate
	reservation    Reservation
	window         Window
	until          time.Time
	last, sequence int64
	closed         bool
}

const epoch = int64(1288834974657)

func New(ctx context.Context, p WindowProvider, project, service string) (*Generator, error) {
	if p == nil {
		return nil, ErrUnavailable
	}
	lease, err := p.Acquire(ctx, project, service)
	if err != nil {
		return nil, err
	}
	g := &Generator{wake: make(chan struct{}, 1), reservation: lease, last: -1, stop: make(chan struct{}), done: make(chan struct{})}
	if err = g.reserve(ctx); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return nil, errors.Join(err, lease.Close(cleanup))
	}
	go g.keepalive()
	return g, nil
}
func (g *Generator) reserve(ctx context.Context) error {
	start := time.Now()
	if !g.until.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, min(2*time.Second, time.Until(g.until)))
		defer cancel()
	}
	w, err := g.reservation.Reserve(ctx)
	if err != nil {
		return err
	}
	if w.Node < 0 || w.Node > 1023 || w.Start < epoch || w.End < w.Start || w.End-epoch >= (1<<41) || w.ValidFor <= 0 {
		return ErrUnavailable
	}
	if g.window.End != 0 && (w.Node != g.window.Node || w.Start <= g.window.End) {
		return errors.New("snowflake: reservation overlaps prior high-water mark")
	}
	if err := g.extend(start, w.ValidFor); err != nil {
		return err
	}
	g.window = w
	return nil
}

// Even a valid reply must arrive before the last proven deadline. A stale
// process cannot regain permission to issue IDs after a pause or GC stall.
func (g *Generator) extend(start time.Time, validFor time.Duration) error {
	now := time.Now()
	deadline := start.Add(validFor)
	if (!g.until.IsZero() && !now.Before(g.until)) || validFor <= 0 || !now.Before(deadline) {
		return ErrUnavailable
	}
	g.until = deadline
	g.paused = false
	return nil
}

func (g *Generator) failed(err error) {
	if (errors.Is(err, ErrTemporary) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && time.Now().Before(g.until) {
		g.paused = true
		return
	}
	g.closed = true
}

// Stopping is irrevocable even when a caller cannot wait for Close to finish.
func (g *Generator) stopping() bool {
	select {
	case <-g.stop:
		return true
	default:
		return false
	}
}

func (g *Generator) Next(ctx context.Context) (int64, error) {
	for {
		id, wait, err := g.tryNext(ctx)
		if wait == 0 {
			return id, err
		}
		// Do not monopolize the generator while waiting for the clock to catch
		// up to a previous owner's high-water mark or for a sequence rollover.
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-g.stop:
			timer.Stop()
			return 0, ErrUnavailable
		case <-g.done:
			timer.Stop()
			return 0, ErrUnavailable
		case <-timer.C:
		}
	}
}

func (g *Generator) tryNext(ctx context.Context) (int64, time.Duration, error) {
	if g.stopping() {
		return 0, 0, ErrUnavailable
	}
	if err := g.mu.lock(ctx, g.stop); err != nil {
		return 0, 0, err
	}
	defer g.mu.Unlock()
	// A ready gate and cancellation can race in the select.
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if g.closed || g.paused || g.stopping() || !time.Now().Before(g.until) {
		return 0, 0, ErrUnavailable
	}
	now := time.Now().UnixMilli()
	if now < g.last {
		g.closed = true
		g.notify()
		return 0, 0, errors.New("snowflake: wall clock moved backwards")
	}
	stamp := max(now, g.window.Start)
	sequence := int64(0)
	if stamp == g.last {
		sequence = g.sequence + 1
		if sequence > 4095 {
			stamp++
			sequence = 0
		}
	}
	if stamp > g.window.End {
		if err := g.reserve(ctx); err != nil {
			g.failed(err)
			g.notify()
			return 0, 0, err
		}
		if stamp < g.window.Start {
			stamp = g.window.Start
			sequence = 0
		}
	}
	if stamp > g.window.End || !time.Now().Before(g.until) {
		return 0, 0, ErrUnavailable
	}
	if d := stamp - time.Now().UnixMilli(); d > 0 {
		return 0, time.Duration(d) * time.Millisecond, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	// Do not commit the sequence if cancellation, shutdown or lease expiry
	// won the race while waiting for the coordinator.
	if g.stopping() || !time.Now().Before(g.until) {
		return 0, 0, ErrUnavailable
	}
	g.last, g.sequence = stamp, sequence
	return (stamp-epoch)<<22 | g.window.Node<<12 | sequence, 0, nil
}

func (g *Generator) notify() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

func (g *Generator) renew() error {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), min(2*time.Second, time.Until(g.until)))
	defer cancel()
	if lease, ok := g.reservation.(Renewer); ok {
		ttl, err := lease.Renew(ctx)
		if err != nil {
			return err
		}
		return g.extend(start, ttl)
	}
	return g.reserve(ctx)
}

func (g *Generator) keepalive() {
	defer close(g.done)
	g.mu.Lock()
	interval := min(2*time.Second, time.Until(g.until)/2)
	g.mu.Unlock()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-g.wake:
		case <-timer.C:
		}
		g.mu.Lock()
		if g.stopping() || !time.Now().Before(g.until) {
			g.closed = true
		}
		if !g.closed {
			if err := g.renew(); err != nil {
				g.failed(err)
			}
		}
		if g.closed {
			g.mu.Unlock()
			return
		}
		interval = min(2*time.Second, time.Until(g.until)/2)
		if g.paused {
			interval = min(200*time.Millisecond, time.Until(g.until))
		}
		g.mu.Unlock()
		timer.Reset(interval)
	}
}

func (g *Generator) Close(ctx context.Context) error {
	g.stopOnce.Do(func() { close(g.stop) })
	select {
	case <-g.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := g.mu.lock(ctx, nil); err != nil {
		return err
	}
	defer g.mu.Unlock()
	g.closed = true
	return g.reservation.Close(ctx)
}

var defaultMu sync.RWMutex
var defaultGenerator *Generator

func Initialize(ctx context.Context, p WindowProvider, project, service string) error {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultGenerator != nil {
		return errors.New("snowflake: already initialized")
	}
	g, err := New(ctx, p, project, service)
	if err == nil {
		defaultGenerator = g
	}
	return err
}

// InitSnowflake is a fail-closed compatibility bridge; random fallback is removed.
func InitSnowflake(ctx context.Context, p NodeProvider, project, service string) {
	wp, ok := p.(WindowProvider)
	if !ok {
		panic("snowflake: provider must support exclusive timestamp reservations")
	}
	if err := Initialize(ctx, wp, project, service); err != nil {
		panic(err)
	}
}
func NextInt64(ctx context.Context) (int64, error) {
	defaultMu.RLock()
	g := defaultGenerator
	defaultMu.RUnlock()
	if g == nil {
		return 0, ErrUnavailable
	}
	return g.Next(ctx)
}
func NextString(ctx context.Context) (string, error) {
	v, err := NextInt64(ctx)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(v, 10), nil
}
func NewIdInt64() int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	v, err := NextInt64(ctx)
	if err != nil {
		panic(err)
	}
	return v
}
func NewIdString() string { return strconv.FormatInt(NewIdInt64(), 10) }
func Close(ctx context.Context) error {
	defaultMu.RLock()
	g := defaultGenerator
	defaultMu.RUnlock()
	if g == nil {
		return nil
	}
	return g.Close(ctx)
}

// Wait surfaces renewal failure to an application lifecycle supervisor.
func (g *Generator) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.done:
		select {
		case <-g.stop:
			return nil
		default:
			return ErrUnavailable
		}
	}
}
func Wait() error {
	defaultMu.RLock()
	g := defaultGenerator
	defaultMu.RUnlock()
	if g == nil {
		return ErrUnavailable
	}
	return g.Wait(context.Background())
}
