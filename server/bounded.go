// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/otfabric/go-openadr/internal/decide"
	"github.com/otfabric/go-openadr/internal/guard"
)

// gate bounds the calls of one kind of the application's code that the
// VTN makes on a goroutine of its own and gives up on at a bound of its
// own (see boundedCall), by owner: while a call of an owner that was given
// up on has not returned, no other call of that owner is made, so that a
// call that never returns costs one goroutine, not one per call, and holds
// up the calls of its owner only. A gate whose most is above zero also
// bounds the calls given up on that have not returned, of all owners
// together: at most most; past that, no call is made of an owner that has
// none of them. A gate whose most is zero has one owner, "": the calls of
// all are held up by one.
type gate struct {
	most  int
	mu    sync.Mutex
	stuck map[string]int
	total int
}

// admit reports whether a call of owner may be made.
func (g *gate) admit(owner string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.most <= 0 {
		owner = ""
	}
	return g.stuck[owner] <= 0 && (g.most <= 0 || g.total < g.most)
}

// abandoned accounts for a call of owner that was given up on and has not
// returned.
func (g *gate) abandoned(owner string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.most <= 0 {
		owner = ""
	}
	if g.stuck == nil {
		g.stuck = map[string]int{}
	}
	// The call may have returned already, and said so first: the counts
	// come right either way.
	if g.stuck[owner]++; g.stuck[owner] == 0 {
		delete(g.stuck, owner)
	}
	g.total++
}

// running returns the number of calls given up on that have not returned.
func (g *gate) running() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total
}

// returned accounts for a call of owner given up on that has returned.
func (g *gate) returned(owner string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.most <= 0 {
		owner = ""
	}
	if g.stuck == nil {
		g.stuck = map[string]int{}
	}
	if g.stuck[owner]--; g.stuck[owner] == 0 {
		delete(g.stuck, owner)
	}
	g.total--
}

// writeGate bounds the store calls of writes that commit gave up on and
// that have not returned, by object and by client. While those of a write
// of an object run, no other write of it is made. A client has a share of
// the most there may be in all, below it: a client at its share makes no
// write until one returns, and the writes of other clients go on. Writes
// that were under way together can all be given up on: those of a client
// beyond its share count as running, but take no place of the others.
type writeGate struct {
	most    int
	mu      sync.Mutex
	objects map[string]int
	clients map[string]int
	// taken is how many of most are taken: of each client, at most its
	// share. total is how many run.
	taken, total int
}

// share is what one client may take of most: an eighth, and at least one.
func (g *writeGate) share() int { return max(1, g.most/8) }

// admit reports whether a write of object by client may be made.
func (g *writeGate) admit(client, object string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.objects[object] == 0 && g.clients[client] < g.share() && g.taken < g.most
}

// abandoned accounts for a write that was given up on and whose store
// calls have not returned.
func (g *writeGate) abandoned(client, object string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.objects == nil {
		g.objects, g.clients = map[string]int{}, map[string]int{}
	}
	g.objects[object]++
	if g.clients[client]++; g.clients[client] <= g.share() {
		g.taken++
	}
	g.total++
}

// returned accounts for a write given up on whose store calls have
// returned. It is called after abandoned for the same write.
func (g *writeGate) returned(client, object string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.objects[object]--; g.objects[object] == 0 {
		delete(g.objects, object)
	}
	if g.clients[client]--; g.clients[client] < g.share() {
		g.taken--
	}
	if g.clients[client] == 0 {
		delete(g.clients, client)
	}
	g.total--
}

// running returns the number of writes given up on whose store calls have
// not returned.
func (g *writeGate) running() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total
}

// errPrepNotCalled is the error of a read of the preparation of
// notifications that was not made (see within).
var errPrepNotCalled = errors.New("server: the store was not read: an earlier read that did not return in time still runs, or the preparation of notifications ran out of time")

// gateOf returns the gate of a read of the preparation of notifications:
// that of Config.Now, or that of the store.
func (s *Server) gateOf(callback string) *gate {
	if callback == "Config.Now" {
		return &s.nowGate
	}
	return &s.readGate
}

// callOutcome is what became of a bounded call.
type callOutcome int

const (
	// callReturned: the call returned in time.
	callReturned callOutcome = iota
	// callFailed: the call panicked or called runtime.Goexit; it is
	// logged.
	callFailed
	// callAbandoned: the call did not return before ctx ended; it is
	// counted (ServerStats.AbandonedCalls) and keeps its goroutine until
	// it returns.
	callAbandoned
	// callRefused: the call was not made, because one before it that was
	// abandoned has not returned yet.
	callRefused
)

// boundedCall calls f, the application's code that callback names, for
// owner, on a goroutine of its own, and waits for it until ctx ends: the
// bound of the library, never only the caller's. g refuses the call while
// an earlier one of the owner that was abandoned still runs (see gate). f
// must not touch what the caller keeps: it returns what it has to say.
func boundedCall[T any](s *Server, g *gate, owner string, ctx context.Context, callback string, f func(ctx context.Context) T) (T, callOutcome) {
	var zero T
	v, fail, ok, refused := within(s, g, owner, ctx, callback, func() T { return f(ctx) })
	switch {
	case refused:
		return zero, callRefused
	case fail != nil:
		s.reportLater(fail)
		return zero, callFailed
	case !ok:
		s.stats.abandoned.Add(1)
		return zero, callAbandoned
	}
	return v, callReturned
}

// within is guard.Within with the budget of g: f, the application's code
// that callback names, is called for owner on a goroutine of its own, and
// waited for until ctx ends. It is not called (refused, counted in
// ServerStats.CallsRefused) when ctx has ended already, or while g refuses
// it: while an earlier call of owner that was given up on has not
// returned, or as many of all owners as g allows. A call given up on (ok
// false, no Failure) keeps its place in g until it returns: a call that
// does not return costs one goroutine, and is not replaced. The caller
// counts it.
func within[T any](s *Server, g *gate, owner string, ctx context.Context, callback string, f func() T) (v T, fail *guard.Failure, ok, refused bool) {
	return withinThen(s, g, owner, ctx, callback, f, nil)
}

// withinThen is within, and calls late, when it is not nil, once a call
// that was given up on has ended (returned, panicked or ended its
// goroutine): on the goroutine of the call after it has left its place in
// g, or on the caller's when the call ended as the caller gave up on it.
func withinThen[T any](s *Server, g *gate, owner string, ctx context.Context, callback string, f func() T, late func()) (v T, fail *guard.Failure, ok, refused bool) {
	if decide.Over(ctx) || !g.admit(owner) {
		s.stats.refused.Add(1)
		return v, nil, false, true
	}
	// 0: running, 1: returned, 2: abandoned.
	var state atomic.Int32
	v, fail, ok = guard.Within(ctx, callback, func() T {
		defer func() {
			if !state.CompareAndSwap(0, 1) {
				// It was abandoned: the next call may be made.
				g.returned(owner)
				if late != nil {
					late()
				}
			}
		}()
		return f()
	})
	if fail == nil && !ok {
		if state.CompareAndSwap(0, 2) {
			g.abandoned(owner)
		} else if late != nil {
			// It ended as the wait did, and is given up on all the same.
			late()
		}
	}
	return v, fail, ok, false
}
