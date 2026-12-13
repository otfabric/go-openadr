// SPDX-License-Identifier: MIT

package websocket

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	openadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/client"
	"github.com/otfabric/go-openadr/internal/guard/guardtest"
)

// Security-event capacity of the Subscriber (otfabric/engineering OBS-R03,
// since v0.16.0): OnConnected and OnDisconnected are security reports. They
// wait on a lane of their own (securityObservations places) that never
// calls the Logger, apart from the log entries (observations places), such
// as the one for each notification dropped. The tests hand the callbacks
// over as the Subscriber's goroutine does, with no VTN; they are
// deterministic: testing/synctest, and gates the test opens.

// gatedLog is a slog.Handler that counts its entries and blocks on each
// while gate is set.
type gatedLog struct {
	entries atomic.Int32
	gate    chan struct{}
}

func (*gatedLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *gatedLog) Handle(context.Context, slog.Record) error {
	h.entries.Add(1)
	if h.gate != nil {
		<-h.gate
	}
	return nil
}
func (h *gatedLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *gatedLog) WithGroup(string) slog.Handler      { return h }

// secMetrics counts its callbacks. OnDisconnected blocks while its gate
// is set; OnConnected panics once while panicConnected is set.
type secMetrics struct {
	connected, disconnected atomic.Int32
	disconnectGate          chan struct{}
	panicConnected          atomic.Bool
}

func (m *secMetrics) OnConnected() {
	m.connected.Add(1)
	if m.panicConnected.CompareAndSwap(true, false) {
		guardtest.Stop()
	}
}

func (m *secMetrics) OnDisconnected(error) {
	m.disconnected.Add(1)
	if m.disconnectGate != nil {
		<-m.disconnectGate
	}
}

func (*secMetrics) OnReceived() {}

func secSubscriber(t *testing.T, m *secMetrics, log *slog.Logger) *Subscriber {
	t.Helper()
	s, err := NewSubscriber(SubscriberConfig{
		Dial:   func(ctx context.Context) (*client.NotificationStream, error) { <-ctx.Done(); return nil, ctx.Err() },
		Notify: func(context.Context, openadr.Notification) {}, Metrics: m, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func lost(s *Subscriber) {
	s.securityMetric("Metrics.OnDisconnected", func(m Metrics) { m.OnDisconnected(errors.New("connection lost")) })
}

// While the Logger blocks and the lane of the log entries is full, with
// more entries dropped (one per notification dropped, say), OnConnected
// and OnDisconnected are still made: ordinary traffic takes none of their
// places, and the losses are counted apart.
func TestOBSR03_OrdinarySaturationLeavesSecurityReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &gatedLog{gate: make(chan struct{})}
		m := &secMetrics{}
		s := secSubscriber(t, m, slog.New(h))
		for range observations + 10 {
			s.warn("websocket: notification queue full, notification dropped", nil)
		}
		synctest.Wait()
		s.securityMetric("Metrics.OnConnected", Metrics.OnConnected)
		lost(s)
		synctest.Wait()
		if h.entries.Load() != 1 || m.connected.Load() != 1 || m.disconnected.Load() != 1 {
			t.Fatalf("log entries %d, OnConnected %d, OnDisconnected %d while the Logger blocks: want 1 each",
				h.entries.Load(), m.connected.Load(), m.disconnected.Load())
		}
		st := s.Stats()
		if st.ObservationsDropped == 0 || st.SecurityEventsDropped != 0 {
			t.Errorf("ObservationsDropped %d, SecurityEventsDropped %d: want ordinary losses only", st.ObservationsDropped, st.SecurityEventsDropped)
		}
		close(h.gate)
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// A flood of security reports while OnDisconnected blocks drops and counts
// past securityObservations, in SecurityEventsDropped and in the total;
// the log entries go on meanwhile.
func TestOBSR03_SecurityFloodIsBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &gatedLog{}
		m := &secMetrics{disconnectGate: make(chan struct{})}
		s := secSubscriber(t, m, slog.New(h))
		lost(s)
		synctest.Wait() // the first blocks
		const reports = securityObservations + 36
		for range reports - 1 {
			lost(s)
		}
		s.warn("websocket: connection to the VTN lost", nil)
		synctest.Wait()
		if h.entries.Load() != 1 {
			t.Errorf("%d log entries while OnDisconnected blocks, want 1", h.entries.Load())
		}
		want := uint64(reports - 1 - securityObservations)
		if st := s.Stats(); st.SecurityEventsDropped != want || st.ObservationsDropped != want {
			t.Errorf("SecurityEventsDropped %d, ObservationsDropped %d: want %d each", st.SecurityEventsDropped, st.ObservationsDropped, want)
		}
		close(m.disconnectGate)
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := m.disconnected.Load(); got != 1+securityObservations {
			t.Errorf("OnDisconnected made %d times, want %d", got, 1+securityObservations)
		}
	})
}

// An OnConnected that panics is logged through the lane of the log
// entries, and the report lane goes on with the next report.
func TestOBSR03_SecurityReportFailureLoggedOnTheLogLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := guardtest.NewHandler()
		m := &secMetrics{}
		m.panicConnected.Store(true)
		s := secSubscriber(t, m, h.Logger())
		s.securityMetric("Metrics.OnConnected", Metrics.OnConnected)
		lost(s)
		if err := s.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m.connected.Load() != 1 || m.disconnected.Load() != 1 {
			t.Errorf("OnConnected %d, OnDisconnected %d: want 1 and 1", m.connected.Load(), m.disconnected.Load())
		}
		if n := h.Failures("Metrics.OnConnected"); n != 1 {
			t.Errorf("%d failures of OnConnected logged, want 1", n)
		}
	})
}

// Shutdown with both lanes blocked returns within its context, counts what
// it discarded of each (the security reports apart, and in the total) and
// both callbacks it left running.
func TestOBSR03_ShutdownWithBothLanesBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &gatedLog{gate: make(chan struct{})}
		m := &secMetrics{disconnectGate: make(chan struct{})}
		s := secSubscriber(t, m, slog.New(h))
		for range 3 {
			s.warn("websocket: a warning", nil)
			lost(s)
		}
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		began := time.Now()
		if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v, want context.DeadlineExceeded", err)
		}
		if took := time.Since(began); took > time.Second {
			t.Errorf("Shutdown took %v, past its context", took)
		}
		st := s.Stats()
		if st.SecurityEventsDiscarded != 2 || st.ObservationsDiscarded != 4 || st.AbandonedCallbacks != 2 {
			t.Errorf("SecurityEventsDiscarded %d, ObservationsDiscarded %d, AbandonedCallbacks %d: want 2, 4 and 2",
				st.SecurityEventsDiscarded, st.ObservationsDiscarded, st.AbandonedCallbacks)
		}
		close(h.gate)
		close(m.disconnectGate)
		synctest.Wait()
	})
}
