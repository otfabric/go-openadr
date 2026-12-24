// SPDX-License-Identifier: MIT

package webhook_test

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-openadr/notification/webhook"
)

// shareSender is a Sender with an HTTPClient whose requests to hosts that
// begin with "hang" do not return until release is called.
func shareSender(workers int) (s *webhook.Sender, tr *boundTransport, release func()) {
	tr = newBoundTransport()
	var once sync.Once
	s = webhook.NewSender(webhook.SenderConfig{AllowInsecure: true, Workers: workers, Attempts: 1, Timeout: time.Second,
		HTTPClient: &http.Client{Transport: tr}})
	return s, tr, func() { once.Do(func() { close(tr.release) }) }
}

// settle waits until the Sender has nothing left to do but what hangs.
func settle() {
	time.Sleep(time.Hour)
	synctest.Wait()
}

func closeSender(t *testing.T, s *webhook.Sender) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// The abandoned requests of one owner, on however many hosts, leave
// another owner its place, for every number of workers.
func TestSenderAbandonedRequestsOfOneOwnerLeaveOthersTheirPlace(t *testing.T) {
	for _, workers := range []int{1, 2, 3, 4, 8, 9, 16, 32} {
		t.Run(fmt.Sprintf("Workers %d", workers), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, tr, release := shareSender(workers)
				defer release()
				for i := range 5 * workers {
					s.SendFor("bob", fmt.Sprintf("http://hang%d.test/hook", i), "", []byte(`{}`), nil)
				}
				settle()
				if in, want := int(tr.hanging.Load()), max(1, workers/2); in != want {
					t.Errorf("%d abandoned requests of one owner run, want %d", in, want)
				}
				var err error
				s.SendFor("alice", "http://ok.test/hook", "", []byte(`{}`), func(e error) { err = e })
				settle()
				if st := s.Stats(); err != nil || st.Delivered != 1 {
					t.Errorf("another owner's notification: %v, Delivered %d; want it delivered", err, st.Delivered)
				}
				release()
				synctest.Wait()
				if n := s.Stats().AbandonedRequestsRunning; n != 0 {
					t.Errorf("AbandonedRequestsRunning = %d after the requests returned, want 0", n)
				}
				closeSender(t, s)
			})
		})
	}
}

// An owner with as many abandoned requests as its share has no request
// made to any host until one returns, and what is not made is counted.
func TestSenderOwnerAtItsShareOfAbandonedRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, tr, release := shareSender(8)
		defer release()
		for i := range 6 {
			s.SendFor("bob", fmt.Sprintf("http://hang%d.test/hook", i), "", []byte(`{}`), nil)
		}
		settle()
		// Two more: one to a host with a request that did not return, one to
		// a host that answers.
		s.SendFor("bob", "http://hang0.test/hook", "", []byte(`{}`), nil)
		var err error
		s.SendFor("bob", "http://ok.test/hook", "", []byte(`{}`), func(e error) { err = e })
		settle()
		if err == nil {
			t.Error("a request was made for an owner at its share")
		}
		if st := s.Stats(); tr.hanging.Load() != 4 || st.AbandonedRequestsRunning != 4 || st.RequestsNotMade != 4 || st.OwnerRequestsNotMade != 3 {
			t.Errorf("Stats = %+v, want AbandonedRequestsRunning 4, RequestsNotMade 4, OwnerRequestsNotMade 3", st)
		}
		release()
		synctest.Wait()
		s.SendFor("bob", "http://ok.test/hook", "", []byte(`{}`), nil)
		settle()
		if st := s.Stats(); st.Delivered != 1 {
			t.Errorf("Delivered = %d after the requests returned, want 1", st.Delivered)
		}
		closeSender(t, s)
	})
}

// The abandoned requests of all owners together stay within four times
// Workers, and a request that returns in time takes no place.
func TestSenderAbandonedRequestsOfAllOwnersHaveATotal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, tr, release := shareSender(2)
		defer release()
		for i := range 10 {
			s.SendFor("early", fmt.Sprintf("http://ok%d.test/hook", i), "", []byte(`{}`), nil)
		}
		settle()
		for i := range 10 {
			s.SendFor(fmt.Sprintf("owner%d", i), fmt.Sprintf("http://hang%d.test/hook", i), "", []byte(`{}`), nil)
			settle()
		}
		if st := s.Stats(); st.Delivered != 10 || tr.hanging.Load() != 8 || st.RequestsNotMade != 2 || st.OwnerRequestsNotMade != 0 {
			t.Errorf("%d requests run, Stats = %+v; want 8, Delivered 10, RequestsNotMade 2, OwnerRequestsNotMade 0", tr.hanging.Load(), st)
		}
		release()
		synctest.Wait()
		closeSender(t, s)
	})
}
