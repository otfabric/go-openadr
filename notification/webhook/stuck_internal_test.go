package webhook

import "testing"

// TestRequestReturnedBeforeAbandonedIsCounted: a request can return between
// being marked abandoned and being counted. Its host is free afterwards, in
// either order.
func TestRequestReturnedBeforeAbandonedIsCounted(t *testing.T) {
	const host = "webhook.example"
	for name, calls := range map[string][]func(*Sender, string){
		"abandoned first": {(*Sender).requestAbandoned, (*Sender).requestReturned},
		"returned first":  {(*Sender).requestReturned, (*Sender).requestAbandoned},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Sender{stuck: map[string]int{}, stuckMost: 1, ownerRequests: map[string]int{}, stuckPerOwner: 1}
			for _, call := range calls {
				call(s, host)
			}
			if err := s.admitRequest(host, ""); err != nil {
				t.Errorf("the host stays blocked: %v", err)
			}
			if n := s.stuckRunning(); n != 0 || len(s.stuck) != 0 {
				t.Errorf("running %d, hosts %v after the request returned", n, s.stuck)
			}
		})
	}
}
