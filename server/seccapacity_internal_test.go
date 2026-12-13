// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	openadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/internal/guard/guardtest"
	"github.com/otfabric/go-openadr/server/storage"
)

// Security-event capacity of the VTN (otfabric/engineering OBS-R03, since
// v0.16.0): NotificationLossMetrics.OnNotificationsLost is a security
// report. It waits on a lane of its own (securityQueue places), which never
// calls the Logger, apart from the log entries and the NotificationMetrics
// callbacks (observationQueue places). The tests are deterministic:
// testing/synctest, and gates that the test opens.

// secMetrics is Metrics with NotificationMetrics and
// NotificationLossMetrics. Each callback blocks while its gate is set, and
// OnNotificationsLost panics while panicLost is set.
type secMetrics struct {
	mu                   sync.Mutex
	notified, lost       int
	notifyGate, lossGate chan struct{}
	panicLost            bool
}

func (*secMetrics) OnRequest(string)                      {}
func (*secMetrics) OnResponse(string, int, time.Duration) {}

func (m *secMetrics) OnNotification(string, openadr.ObjectType, openadr.Operation) {
	m.mu.Lock()
	m.notified++
	gate := m.notifyGate
	m.mu.Unlock()
	if gate != nil {
		<-gate
	}
}

func (m *secMetrics) OnNotificationsLost(openadr.ObjectType, int) {
	m.mu.Lock()
	m.lost++
	gate, fail := m.lossGate, m.panicLost
	m.panicLost = false
	m.mu.Unlock()
	if fail {
		guardtest.Stop()
	}
	if gate != nil {
		<-gate
	}
}

func (m *secMetrics) counts() (notified, lost int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notified, m.lost
}

func secServer(t *testing.T, m *secMetrics, h *guardtest.Handler) *Server {
	t.Helper()
	cfg := Config{Store: storage.NewMemory(), Validator: noTokens, TokenURL: "https://idp.example/token", Metrics: m}
	if h != nil {
		cfg.Logger = h.Logger()
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// While an OnNotification blocks and the ordinary lane is full, with more
// log entries and callbacks dropped, OnNotificationsLost is still made:
// ordinary traffic takes none of its places, and the losses are counted
// apart.
func TestOBSR03_OrdinarySaturationLeavesSecurityReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := &secMetrics{notifyGate: release}
		s := secServer(t, m, guardtest.NewHandler())
		sub := subject{kind: openadr.ObjectProgram}
		s.notified(MechanismWebhook, sub, openadr.OperationUpdate)
		synctest.Wait() // the first OnNotification blocks
		for range observationQueue + 10 {
			s.notified(MechanismWebhook, sub, openadr.OperationUpdate)
			s.warnLater("openadr: a warning")
		}
		s.announceLoss(openadr.ObjectProgram, "c", 3)
		synctest.Wait()
		if _, lost := m.counts(); lost != 1 {
			t.Fatalf("OnNotificationsLost made %d times while OnNotification blocks, want 1", lost)
		}
		st := s.Stats()
		if st.ObservationsDropped == 0 || st.SecurityEventsDropped != 0 {
			t.Errorf("ObservationsDropped %d, SecurityEventsDropped %d: want ordinary losses only", st.ObservationsDropped, st.SecurityEventsDropped)
		}
		close(release)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// A flood of security reports while OnNotificationsLost blocks drops and
// counts past securityQueue, in SecurityEventsDropped and in the total;
// the NotificationMetrics callbacks and log entries go on meanwhile.
func TestOBSR03_SecurityFloodIsBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := &secMetrics{lossGate: release}
		h := guardtest.NewHandler()
		s := secServer(t, m, h)
		s.announceLoss(openadr.ObjectProgram, "c", 1)
		synctest.Wait() // the first OnNotificationsLost blocks
		const flood = securityQueue + 36
		for range flood {
			s.announceLoss(openadr.ObjectProgram, "c", 1)
		}
		s.notified(MechanismWebhook, subject{kind: openadr.ObjectProgram}, openadr.OperationUpdate)
		synctest.Wait()
		if notified, _ := m.counts(); notified != 1 {
			t.Errorf("OnNotification made %d times while OnNotificationsLost blocks, want 1", notified)
		}
		st := s.Stats()
		if st.SecurityEventsDropped != flood-securityQueue || st.ObservationsDropped != st.SecurityEventsDropped {
			t.Errorf("SecurityEventsDropped %d, ObservationsDropped %d: want %d each", st.SecurityEventsDropped, st.ObservationsDropped, flood-securityQueue)
		}
		close(release)
		synctest.Wait()
		if _, lost := m.counts(); lost != 1+securityQueue {
			t.Errorf("OnNotificationsLost made %d times, want %d", lost, 1+securityQueue)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// An OnNotificationsLost that panics is logged through the log lane, and
// the report lane goes on with the next report.
func TestOBSR03_SecurityReportFailureLoggedOnTheLogLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &secMetrics{panicLost: true}
		h := guardtest.NewHandler()
		s := secServer(t, m, h)
		s.announceLoss(openadr.ObjectProgram, "c", 1)
		s.announceLoss(openadr.ObjectProgram, "c", 2)
		synctest.Wait()
		if _, lost := m.counts(); lost != 2 {
			t.Errorf("OnNotificationsLost made %d times, want 2", lost)
		}
		if n := h.Failures("NotificationLossMetrics.OnNotificationsLost"); n != 1 {
			t.Errorf("%d failures of OnNotificationsLost logged, want 1", n)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// Shutdown with both lanes blocked returns within its context, counts what
// it discarded of each (the security reports apart, and in the total) and
// both callbacks it left running.
func TestOBSR03_ShutdownWithBothLanesBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		notify, loss := make(chan struct{}), make(chan struct{})
		m := &secMetrics{notifyGate: notify, lossGate: loss}
		s := secServer(t, m, nil)
		sub := subject{kind: openadr.ObjectProgram}
		for range 4 {
			s.notified(MechanismWebhook, sub, openadr.OperationUpdate)
		}
		for range 3 {
			s.announceLoss(openadr.ObjectProgram, "c", 1)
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
		if st.SecurityEventsDiscarded != 2 || st.ObservationsDiscarded != 3+2 || st.ShutdownAbandoned != 2 {
			t.Errorf("SecurityEventsDiscarded %d, ObservationsDiscarded %d, ShutdownAbandoned %d: want 2, 5 and 2",
				st.SecurityEventsDiscarded, st.ObservationsDiscarded, st.ShutdownAbandoned)
		}
		close(notify)
		close(loss)
		synctest.Wait()
	})
}
