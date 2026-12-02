package traffic

import (
	"sync"
	"sync/atomic"
)

type flightCall[T any] struct {
	wg  sync.WaitGroup
	val T
	err error
}

// Singleflight coalesces concurrent identical operations (such as OAuth token renewal on 401)
// so only one network call executes while concurrent callers share the outcome.
type Singleflight[T any] struct {
	mu          sync.Mutex
	calls       map[string]*flightCall[T]
	sharedCalls atomic.Uint64
}

func NewSingleflight[T any]() *Singleflight[T] {
	return &Singleflight[T]{
		calls: make(map[string]*flightCall[T]),
	}
}

func (g *Singleflight[T]) Do(key string, fn func() (T, error)) (T, bool, error) {
	g.mu.Lock()
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		g.sharedCalls.Add(1)
		c.wg.Wait()
		return c.val, true, c.err
	}
	c := &flightCall[T]{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		c.wg.Done()
	}()

	c.val, c.err = fn()
	return c.val, false, c.err
}

func (g *Singleflight[T]) SharedCount() uint64 {
	return g.sharedCalls.Load()
}
