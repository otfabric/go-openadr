// SPDX-License-Identifier: MIT

package server

import (
	"fmt"
	"testing"
)

// A gate refuses the calls of an owner while one of its calls that was
// given up on has not returned, and, with a most, the calls of every owner
// without one when most of them have not returned.
func TestGateByOwner(t *testing.T) {
	g := &gate{most: 2}
	if !g.admit("a") || !g.admit("b") {
		t.Fatal("refused before anything was given up on")
	}
	g.abandoned("a")
	if g.admit("a") || !g.admit("b") {
		t.Error("with a's call given up on, want a refused and b admitted")
	}
	g.abandoned("b")
	if g.admit("c") {
		t.Error("with two calls given up on of a gate of two, c was admitted")
	}
	g.returned("a")
	if !g.admit("a") || !g.admit("c") || g.admit("b") {
		t.Error("once a's call returned, want a and c admitted and b refused")
	}
	// A call that returns before it is accounted as given up on.
	g.returned("b")
	g.returned("c")
	g.abandoned("c")
	if !g.admit("b") || !g.admit("c") || len(g.stuck) != 0 || g.total != 0 {
		t.Errorf("stuck %v, total %d, want none", g.stuck, g.total)
	}

	// A fresh gate told of the return first.
	fresh := &gate{most: 1}
	fresh.returned("d")
	fresh.abandoned("d")
	if !fresh.admit("d") || fresh.total != 0 {
		t.Errorf("stuck %v, total %d, want none", fresh.stuck, fresh.total)
	}

	// Without a most, one owner for all.
	all := &gate{}
	all.abandoned("x")
	if all.admit("y") {
		t.Error("a gate without a most admitted another owner while a call was given up on")
	}
	all.returned("x")
	if !all.admit("y") {
		t.Error("refused once the call returned")
	}
}

// A client's share of the writes given up on is below the most there may
// be of all clients, however small that is: a client at its share, or past
// it by writes that were under way together, leaves the others their
// place, and all clients together still have no more than the most.
func TestWriteGateShareIsBelowTheMost(t *testing.T) {
	for _, tc := range []struct{ most, share int }{{2, 1}, {3, 1}, {4, 1}, {8, 1}, {9, 1}, {stuckMost, 2}, {32, 4}} {
		t.Run(fmt.Sprint(tc.most), func(t *testing.T) {
			g := &writeGate{most: tc.most}
			type write struct{ client, object string }
			var given []write
			giveUp := func(client string) {
				w := write{client, fmt.Sprintf("o%d", len(given))}
				given = append(given, w)
				g.abandoned(w.client, w.object)
			}
			for n := 0; g.admit("a", "new"); n++ {
				if n == tc.most {
					t.Fatalf("client a had %d writes given up on, and one more admitted", n)
				}
				giveUp("a")
			}
			if g.total != tc.share || g.share() >= tc.most {
				t.Errorf("client a has %d of %d, share %d; want %d, below the most", g.total, tc.most, g.share(), tc.share)
			}
			if g.admit("b", "o0") || !g.admit("b", "new") {
				t.Error("want b refused for the object of a's write and admitted for another")
			}
			// Writes of a under way together, all given up on.
			for range 2 * tc.most {
				giveUp("a")
			}
			if !g.admit("b", "new") || g.running() != tc.share+2*tc.most {
				t.Errorf("with %d writes of a given up on, b admitted %v; want %d and true", g.running(), g.admit("b", "new"), tc.share+2*tc.most)
			}
			// The other clients take what is left, and no more.
			others := 0
			for c := 0; g.admit(fmt.Sprint("c", c/tc.share), "new"); c++ {
				if others++; others > tc.most {
					t.Fatal("the writes of the other clients have no bound")
				}
				giveUp(fmt.Sprint("c", c/tc.share))
			}
			if others != tc.most-tc.share || g.admit("b", "new") {
				t.Errorf("the other clients have %d, want %d and then none", others, tc.most-tc.share)
			}
			for i, w := range given {
				g.returned(w.client, w.object)
				if g.taken < 0 || g.taken > tc.most || g.total != len(given)-1-i {
					t.Fatalf("after %d returned: taken %d, total %d", i+1, g.taken, g.total)
				}
			}
			if g.taken != 0 || len(g.clients) != 0 || len(g.objects) != 0 || !g.admit("a", "o0") {
				t.Errorf("after all returned: taken %d, clients %v, objects %v; want none", g.taken, g.clients, g.objects)
			}
		})
	}
}
