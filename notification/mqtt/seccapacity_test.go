// SPDX-License-Identifier: MIT

package mqtt

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	openadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/internal/guard/guardtest"
)

// Security-event capacity of the Publisher and the Subscriber
// (otfabric/engineering OBS-R03, since v0.16.0): OnConnected,
// OnDisconnected, OnDropped and OnLateAck are security reports. They wait
// on a lane of their own (securityObservations places) that never calls
// the Logger, apart from OnPublished and the log entries (observations
// places). The tests hand the callbacks to the observer as the Publisher's
// and the Subscriber's goroutines do, with no broker; they are
// deterministic: testing/synctest, and gates the test opens.

// secMetrics counts its callbacks. OnPublished and OnDisconnected block
// while their gate is set; OnDisconnected panics once while panicLost is
// set.
type secMetrics struct {
	published, disconnected, lateAcks atomic.Int32
	publishGate, disconnectGate       chan struct{}
	panicLost                         atomic.Bool
}

func (*secMetrics) OnConnected() {}
func (*secMetrics) OnDropped()   {}
func (*secMetrics) OnReceived()  {}
func (m *secMetrics) OnLateAck() { m.lateAcks.Add(1) }

func (m *secMetrics) OnPublished() {
	m.published.Add(1)
	if m.publishGate != nil {
		<-m.publishGate
	}
}

func (m *secMetrics) OnDisconnected(error) {
	m.disconnected.Add(1)
	if m.panicLost.CompareAndSwap(true, false) {
		guardtest.Stop()
	}
	if m.disconnectGate != nil {
		<-m.disconnectGate
	}
}

func secPublisher(t *testing.T, m *secMetrics, h *guardtest.Handler) *Publisher {
	t.Helper()
	cfg := PublisherConfig{Broker: Broker{URL: boundBroker}, Metrics: m}
	if h != nil {
		cfg.Logger = h.Logger()
	}
	p, err := NewPublisher(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func disconnected(o *observer) {
	o.securityMetric("Metrics.OnDisconnected", func(m Metrics) { m.OnDisconnected(errors.New("connection lost")) })
}

// While OnPublished blocks and the ordinary lane is full, with more
// callbacks and log entries dropped, OnDisconnected and OnLateAck are
// still made: ordinary traffic takes none of their places, and the losses
// are counted apart.
func TestPublisherOBSR03_OrdinarySaturationLeavesSecurityReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, releaseDial := fakeDial(t, false)
		defer releaseDial()
		m := &secMetrics{publishGate: make(chan struct{})}
		p := secPublisher(t, m, guardtest.NewHandler())
		for range observations + 10 {
			p.obs.metric("Metrics.OnPublished", Metrics.OnPublished)
			p.obs.warn("mqtt: a warning")
		}
		synctest.Wait()
		disconnected(p.obs)
		p.obs.lateAck(&p.counts.lateAcks)()
		synctest.Wait()
		if m.published.Load() != 1 || m.disconnected.Load() != 1 || m.lateAcks.Load() != 1 {
			t.Fatalf("OnPublished %d, OnDisconnected %d, OnLateAck %d while OnPublished blocks: want 1 each",
				m.published.Load(), m.disconnected.Load(), m.lateAcks.Load())
		}
		st := p.Stats()
		if st.ObservationsDropped == 0 || st.SecurityEventsDropped != 0 {
			t.Errorf("ObservationsDropped %d, SecurityEventsDropped %d: want ordinary losses only", st.ObservationsDropped, st.SecurityEventsDropped)
		}
		close(m.publishGate)
		if err := p.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// A flood of security reports while OnDisconnected blocks drops and counts
// past securityObservations, in SecurityEventsDropped and in the total;
// OnPublished goes on meanwhile. So for the Subscriber's Stats.
func TestOBSR03_SecurityFloodIsBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, releaseDial := fakeDial(t, false)
		defer releaseDial()
		m := &secMetrics{disconnectGate: make(chan struct{})}
		p := secPublisher(t, m, nil)
		s, err := NewSubscriber(SubscriberConfig{Broker: Broker{URL: boundBroker}, Topics: []string{"bound/#"},
			Notify: func(context.Context, string, openadr.Notification) {}, Metrics: m})
		if err != nil {
			t.Fatal(err)
		}
		const reports = securityObservations + 36
		for _, o := range []*observer{p.obs, s.obs} {
			disconnected(o)
			synctest.Wait() // the first blocks
			for range reports - 1 {
				disconnected(o)
			}
			o.metric("Metrics.OnPublished", Metrics.OnPublished)
		}
		synctest.Wait()
		if m.published.Load() != 2 {
			t.Errorf("OnPublished made %d times while OnDisconnected blocks, want 2", m.published.Load())
		}
		want := uint64(reports - 1 - securityObservations)
		if st := p.Stats(); st.SecurityEventsDropped != want || st.ObservationsDropped != want {
			t.Errorf("Publisher: SecurityEventsDropped %d, ObservationsDropped %d: want %d each", st.SecurityEventsDropped, st.ObservationsDropped, want)
		}
		if st := s.Stats(); st.SecurityEventsDropped != want || st.ObservationsDropped != want {
			t.Errorf("Subscriber: SecurityEventsDropped %d, ObservationsDropped %d: want %d each", st.SecurityEventsDropped, st.ObservationsDropped, want)
		}
		close(m.disconnectGate)
		if err := p.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := m.disconnected.Load(); got != 2*(1+securityObservations) {
			t.Errorf("OnDisconnected made %d times, want %d", got, 2*(1+securityObservations))
		}
	})
}

// An OnDisconnected that panics is logged through the log lane, and the
// report lane goes on with the next report.
func TestPublisherOBSR03_SecurityReportFailureLoggedOnTheLogLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, releaseDial := fakeDial(t, false)
		defer releaseDial()
		m := &secMetrics{}
		m.panicLost.Store(true)
		h := guardtest.NewHandler()
		p := secPublisher(t, m, h)
		disconnected(p.obs)
		disconnected(p.obs)
		if err := p.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m.disconnected.Load() != 2 {
			t.Errorf("OnDisconnected made %d times, want 2", m.disconnected.Load())
		}
		if n := h.Failures("Metrics.OnDisconnected"); n != 1 {
			t.Errorf("%d failures of OnDisconnected logged, want 1", n)
		}
	})
}

// Close with both lanes blocked returns within its context, counts what it
// discarded of each (the security reports apart, and in the total) and
// both callbacks it left running.
func TestPublisherOBSR03_CloseWithBothLanesBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, releaseDial := fakeDial(t, false)
		defer releaseDial()
		m := &secMetrics{publishGate: make(chan struct{}), disconnectGate: make(chan struct{})}
		p := secPublisher(t, m, nil)
		for range 3 {
			p.obs.metric("Metrics.OnPublished", Metrics.OnPublished)
			disconnected(p.obs)
		}
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		began := time.Now()
		if err := p.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close = %v, want context.DeadlineExceeded", err)
		}
		if took := time.Since(began); took > time.Second {
			t.Errorf("Close took %v, past its context", took)
		}
		st := p.Stats()
		if st.SecurityEventsDiscarded != 2 || st.ObservationsDiscarded != 4 || st.AbandonedCallbacks != 2 {
			t.Errorf("SecurityEventsDiscarded %d, ObservationsDiscarded %d, AbandonedCallbacks %d: want 2, 4 and 2",
				st.SecurityEventsDiscarded, st.ObservationsDiscarded, st.AbandonedCallbacks)
		}
		close(m.publishGate)
		close(m.disconnectGate)
		synctest.Wait()
	})
}
