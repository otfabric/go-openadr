// SPDX-License-Identifier: MIT

package webhook_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-openadr/internal/guard/guardtest"
	"github.com/otfabric/go-openadr/notification/webhook"
)

// Security-event capacity of the Sender (otfabric/engineering OBS-R03,
// since v0.16.0): OnFailed and OnDropped are security reports. They wait
// on a lane of their own (64 places) that never calls the Logger, apart
// from OnDelivered and the log entries (ObservationQueue places). The
// tests are deterministic: testing/synctest, and gates the test opens.

// failTransport fails every request to a "fail*" host, and answers 200 to
// any other.
type failTransport struct{}

func (failTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	if strings.HasPrefix(req.URL.Hostname(), "fail") {
		return nil, errors.New("connection refused")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
}

// gatedMetrics counts its callbacks. OnDelivered and OnFailed block while
// their gate is set; OnFailed panics once while panicFailed is set.
type gatedMetrics struct {
	delivered, failed atomic.Int32
	deliverGate       chan struct{}
	failGate          chan struct{}
	panicFailed       atomic.Bool
}

func (m *gatedMetrics) OnDelivered(int, time.Duration) {
	m.delivered.Add(1)
	if m.deliverGate != nil {
		<-m.deliverGate
	}
}

func (m *gatedMetrics) OnFailed(int, time.Duration, error) {
	m.failed.Add(1)
	if m.panicFailed.CompareAndSwap(true, false) {
		guardtest.Stop()
	}
	if m.failGate != nil {
		<-m.failGate
	}
}

func (*gatedMetrics) OnDropped() {}

func secSender(m *gatedMetrics, h *guardtest.Handler) *webhook.Sender {
	cfg := webhook.SenderConfig{AllowInsecure: true, Workers: 1, Attempts: 1, ObservationQueue: 4,
		HTTPClient: &http.Client{Transport: failTransport{}}, Metrics: m}
	if h != nil {
		cfg.Logger = h.Logger()
	}
	return webhook.NewSender(cfg)
}

// While OnDelivered blocks and the ordinary lane is full, with more
// callbacks and log entries dropped, OnFailed is still made: ordinary
// traffic takes none of its places, and the losses are counted apart.
func TestSenderOBSR03_OrdinarySaturationLeavesSecurityReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &gatedMetrics{deliverGate: make(chan struct{})}
		s := secSender(m, guardtest.NewHandler())
		for range 20 {
			s.Send("http://ok.test/hook", "", []byte(`{}`))
		}
		synctest.Wait()
		s.Send("http://fail.test/hook", "", []byte(`{}`))
		synctest.Wait()
		if m.delivered.Load() != 1 || m.failed.Load() != 1 {
			t.Fatalf("OnDelivered %d, OnFailed %d while OnDelivered blocks: want 1 and 1", m.delivered.Load(), m.failed.Load())
		}
		st := s.Stats()
		if st.ObservationsDropped == 0 || st.SecurityEventsDropped != 0 {
			t.Errorf("ObservationsDropped %d, SecurityEventsDropped %d: want ordinary losses only", st.ObservationsDropped, st.SecurityEventsDropped)
		}
		close(m.deliverGate)
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// A flood of security reports while OnFailed blocks drops and counts past
// 64, in SecurityEventsDropped and in the total; OnDelivered goes on
// meanwhile.
func TestSenderOBSR03_SecurityFloodIsBoundedAndCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &gatedMetrics{failGate: make(chan struct{})}
		s := secSender(m, nil)
		const reports, queue = 100, 64
		s.Send("http://fail.test/hook", "", []byte(`{}`))
		synctest.Wait() // the first OnFailed blocks
		for range reports - 1 {
			s.Send("http://fail.test/hook", "", []byte(`{}`))
		}
		synctest.Wait()
		s.Send("http://ok.test/hook", "", []byte(`{}`))
		synctest.Wait()
		if m.delivered.Load() != 1 {
			t.Errorf("OnDelivered made %d times while OnFailed blocks, want 1", m.delivered.Load())
		}
		st := s.Stats()
		if want := uint64(reports - 1 - queue); st.SecurityEventsDropped != want || st.ObservationsDropped != want {
			t.Errorf("SecurityEventsDropped %d, ObservationsDropped %d: want %d each", st.SecurityEventsDropped, st.ObservationsDropped, want)
		}
		if st.Failed != reports {
			t.Errorf("Failed = %d, want %d: the count does not depend on the callbacks", st.Failed, reports)
		}
		close(m.failGate)
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := m.failed.Load(); got != 1+queue {
			t.Errorf("OnFailed made %d times, want %d", got, 1+queue)
		}
	})
}

// An OnFailed that panics is logged through the log lane, and the report
// lane goes on with the next report.
func TestSenderOBSR03_SecurityReportFailureLoggedOnTheLogLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &gatedMetrics{}
		m.panicFailed.Store(true)
		h := guardtest.NewHandler()
		s := secSender(m, h)
		s.Send("http://fail.test/hook", "", []byte(`{}`))
		s.Send("http://fail.test/hook", "", []byte(`{}`))
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m.failed.Load() != 2 {
			t.Errorf("OnFailed made %d times, want 2", m.failed.Load())
		}
		if n := h.Failures("Metrics.OnFailed"); n != 1 {
			t.Errorf("%d failures of OnFailed logged, want 1", n)
		}
	})
}

// Close with both lanes blocked returns within its context, counts what it
// discarded of each (the security reports apart, and in the total) and
// both callbacks it left running.
func TestSenderOBSR03_CloseWithBothLanesBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &gatedMetrics{deliverGate: make(chan struct{}), failGate: make(chan struct{})}
		s := secSender(m, nil)
		for range 3 {
			s.Send("http://ok.test/hook", "", []byte(`{}`))
			s.Send("http://fail.test/hook", "", []byte(`{}`))
		}
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		began := time.Now()
		if err := s.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close = %v, want context.DeadlineExceeded", err)
		}
		if took := time.Since(began); took > time.Second {
			t.Errorf("Close took %v, past its context", took)
		}
		st := s.Stats()
		if st.SecurityEventsDiscarded != 2 || st.ObservationsDiscarded != 4 || st.AbandonedCallbacks != 2 {
			t.Errorf("SecurityEventsDiscarded %d, ObservationsDiscarded %d, AbandonedCallbacks %d: want 2, 4 and 2",
				st.SecurityEventsDiscarded, st.ObservationsDiscarded, st.AbandonedCallbacks)
		}
		close(m.deliverGate)
		close(m.failGate)
		synctest.Wait()
	})
}
