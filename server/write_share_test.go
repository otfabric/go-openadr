// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	openadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/auth"
	"github.com/otfabric/go-openadr/server"
	"github.com/otfabric/go-openadr/server/storage"
)

// The tests of this file are deterministic, as those of
// library_bounds_test.go.

// shareTokens takes every token for the client ID of a Business Logic
// client.
var shareTokens = auth.ValidatorFunc(func(_ context.Context, token string) (auth.Identity, error) {
	return auth.Identity{ClientID: token, Scopes: auth.BusinessLogicScopes()}, nil
})

// sharePrograms is a program collection whose Create blocks in g, whatever
// its context, for a program whose name begins with "slow".
type sharePrograms struct {
	storage.Collection[openadr.Program, storage.ProgramFilter]
	g *lbGate
}

func (c *sharePrograms) Create(ctx context.Context, v openadr.Program) error {
	if strings.HasPrefix(v.Name, "slow") {
		c.g.block()
	}
	return c.Collection.Create(ctx, v)
}

type shareStore struct {
	storage.Store
	programs *sharePrograms
}

func (s shareStore) Programs() storage.Collection[openadr.Program, storage.ProgramFilter] {
	return s.programs
}

// shareVTN is a VTN on a store in which the creates of slow programs do
// not return until g is opened.
func shareVTN(t *testing.T, g *lbGate) *server.Server {
	t.Helper()
	mem := storage.NewMemory()
	vtn, err := server.New(server.Config{
		Store:     shareStore{Store: mem, programs: &sharePrograms{Collection: mem.Programs(), g: g}},
		Validator: shareTokens, TokenURL: "https://idp.example/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return vtn
}

func shareCreate(vtn http.Handler, client, name string) lbResponse {
	return lbCall(vtn, "POST", "/programs", client, fmt.Sprintf(`{"programName":%q}`, name), "")
}

// The writes of one client whose store calls do not return leave the
// writes of another client their place, whether they came one after the
// other or all at once.
func TestWritesOfOneClientLeaveOthersTheirPlace(t *testing.T) {
	const writes = 20
	for name, write := range map[string]func(vtn http.Handler){
		"one by one": func(vtn http.Handler) {
			for i := range writes {
				shareCreate(vtn, "bl", fmt.Sprintf("slow%d", i))
			}
		},
		"at once": func(vtn http.Handler) {
			var answers []<-chan lbResponse
			for i := range writes {
				answers = append(answers, lbStart(vtn, "POST", "/programs", "bl", fmt.Sprintf(`{"programName":"slow%d"}`, i), ""))
			}
			for _, a := range answers {
				<-a
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newLBGate()
				defer g.open()
				vtn := shareVTN(t, g)
				write(vtn)
				if r := shareCreate(vtn, "bl2", "p"); r.status != http.StatusCreated {
					t.Errorf("another client's create = %d %s, want 201 (%d store calls of the first client run)", r.status, r.body, g.in.Load())
				}
				g.open()
				synctest.Wait()
				if st := vtn.Stats(); st.AbandonedCallsRunning != 0 {
					t.Errorf("AbandonedCallsRunning = %d after the store calls returned, want 0", st.AbandonedCallsRunning)
				}
				_ = vtn.Close()
			})
		})
	}
}

// A client has the store calls of at most two writes given up on: past
// that its writes of any object are answered 503 at once, without a store
// call, and counted, until one returns.
func TestWritesOfAClientAtItsShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newLBGate()
		defer g.open()
		vtn := shareVTN(t, g)
		for i := range 2 {
			if r := shareCreate(vtn, "bl", fmt.Sprintf("slow%d", i)); r.status != http.StatusGatewayTimeout {
				t.Errorf("write %d = %d %s, want 504", i, r.status, r.body)
			}
		}
		for _, name := range []string{"slow2", "p"} {
			if r := shareCreate(vtn, "bl", name); r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "earlier writes") {
				t.Errorf("create of %s past the share = %d %s, want 503 for the earlier writes", name, r.status, r.body)
			}
		}
		if st := vtn.Stats(); g.in.Load() != 2 || st.AbandonedCallsRunning != 2 || st.UncertainWrites != 2 || st.CallsRefused != 2 {
			t.Errorf("%d store calls run, Stats = %+v; want 2, AbandonedCallsRunning 2, UncertainWrites 2, CallsRefused 2", g.in.Load(), st)
		}
		g.open()
		synctest.Wait()
		if r := shareCreate(vtn, "bl", "p"); r.status != http.StatusCreated {
			t.Errorf("create after the store calls returned = %d %s, want 201", r.status, r.body)
		}
		_ = vtn.Close()
	})
}
