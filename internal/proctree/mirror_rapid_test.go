package proctree

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// checker is a Subscriber that asserts the delivery contract as callbacks
// arrive: Removed only after Added and at most once per generation, Exec
// revisions strictly increasing, no generation Added after a newer one of
// its TGID, and nothing at all once the mirror is frozen.
type checker struct {
	t        *rapid.T
	frozen   *bool
	added    map[Gen]bool
	removed  map[Gen]bool
	rev      map[Gen]uint32
	newestTG map[uint32]uint64
}

func (c *checker) Added(m Member) error {
	if *c.frozen {
		c.t.Fatalf("Added %v after freeze", m.Gen)
	}
	if c.added[m.Gen] {
		c.t.Fatalf("Added %v twice", m.Gen)
	}
	if n, ok := c.newestTG[m.TGID]; ok && m.StartNS < n {
		c.t.Fatalf("Added %v after a newer generation (start %d)", m.Gen, n)
	}
	c.added[m.Gen] = true
	c.newestTG[m.TGID] = m.StartNS
	c.rev[m.Gen] = m.ExecRev
	return nil
}

func (c *checker) Exec(m Member) error {
	if *c.frozen {
		c.t.Fatalf("Exec %v after freeze", m.Gen)
	}
	if !c.added[m.Gen] || c.removed[m.Gen] {
		c.t.Fatalf("Exec %v outside its Added..Removed span", m.Gen)
	}
	if m.ExecRev <= c.rev[m.Gen] {
		c.t.Fatalf("Exec %v rev %d not above %d", m.Gen, m.ExecRev, c.rev[m.Gen])
	}
	c.rev[m.Gen] = m.ExecRev
	return nil
}

func (c *checker) Removed(g Gen) error {
	if *c.frozen {
		c.t.Fatalf("Removed %v after freeze", g)
	}
	if !c.added[g] {
		c.t.Fatalf("Removed %v that was never Added", g)
	}
	if c.removed[g] {
		c.t.Fatalf("Removed %v twice", g)
	}
	c.removed[g] = true
	return nil
}

func (c *checker) Signal() Signal { return SignalCFI }

// The kernel model: a small PID space whose lifetimes start at increasing
// times, plus a map that can briefly hold a stale older generation. Events
// reach the mirror late, duplicated or not at all.
func TestMirrorStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		clk := &fakeClock{t: time.Unix(1000, 0)}
		frozen := false
		chk := &checker{t: rt, frozen: &frozen, added: map[Gen]bool{}, removed: map[Gen]bool{},
			rev: map[Gen]uint32{}, newestTG: map[uint32]uint64{}}
		m := newMirror(clk.now, []Subscriber{chk})

		var start uint64 = 100
		kernel := map[Gen]proctreeFollowedVal{} // what followed holds
		var sent []event                        // every event the kernel emitted, for replay

		rt.Repeat(map[string]func(*rapid.T){
			"fork": func(rt *rapid.T) {
				tgid := uint32(rapid.IntRange(1, 4).Draw(rt, "tgid"))
				for g := range kernel {
					if g.TGID == tgid {
						rt.Skip("tgid alive")
					}
				}
				start += uint64(rapid.IntRange(1, 50).Draw(rt, "dt"))
				g := Gen{TGID: tgid, StartNS: start}
				kernel[g] = proctreeFollowedVal{CreatorTgid: 1}
				ev := event{kind: evFork, gen: g, creator: 1}
				sent = append(sent, ev)
				if rapid.Bool().Draw(rt, "deliver") {
					m.apply(ev)
				}
			},
			"exec": func(rt *rapid.T) {
				gens := keys(kernel)
				if len(gens) == 0 {
					rt.Skip("empty")
				}
				g := rapid.SampledFrom(gens).Draw(rt, "gen")
				v := kernel[g]
				v.ExecRev++
				kernel[g] = v
				ev := event{kind: evExec, gen: g, execRev: v.ExecRev}
				sent = append(sent, ev)
				if rapid.Bool().Draw(rt, "deliver") {
					m.apply(ev)
				}
			},
			"exit": func(rt *rapid.T) {
				gens := keys(kernel)
				if len(gens) == 0 {
					rt.Skip("empty")
				}
				g := rapid.SampledFrom(gens).Draw(rt, "gen")
				delete(kernel, g)
				ev := event{kind: evExit, gen: g}
				sent = append(sent, ev)
				if rapid.Bool().Draw(rt, "deliver") {
					m.apply(ev)
				}
			},
			"staleEntry": func(rt *rapid.T) {
				// A bootstrap pass briefly holding an exited, older lifetime.
				tgid := uint32(rapid.IntRange(1, 4).Draw(rt, "tgid"))
				old := Gen{TGID: tgid, StartNS: uint64(rapid.IntRange(1, 99).Draw(rt, "oldstart"))}
				kernel[old] = proctreeFollowedVal{}
				m.reconcile(clone(kernel), func(g Gen) (bool, error) { _, in := kernel[g]; return !in, nil })
				delete(kernel, old)
			},
			"replayLate": func(rt *rapid.T) {
				if len(sent) == 0 {
					rt.Skip("nothing sent")
				}
				m.apply(rapid.SampledFrom(sent).Draw(rt, "late"))
			},
			"reconcile": func(rt *rapid.T) {
				failing := rapid.Bool().Draw(rt, "confirmFails")
				m.reconcile(clone(kernel), func(g Gen) (bool, error) {
					if failing {
						return false, fmt.Errorf("lookup failed")
					}
					_, in := kernel[g]
					return !in, nil
				})
			},
			"tick": func(rt *rapid.T) {
				clk.advance(time.Duration(rapid.IntRange(0, 7000).Draw(rt, "ms")) * time.Millisecond)
				m.expire(clk.now())
			},
			"wrapHistory": func(rt *rapid.T) {
				// Retire more unrelated lifetimes than the history holds,
				// so old generations of the model's TGIDs leave it.
				for i := range uint32(retiredHistoryCap + 1) {
					start++
					m.apply(event{kind: evFork, gen: Gen{TGID: 100 + i, StartNS: start}, creator: 1})
					m.apply(event{kind: evExit, gen: Gen{TGID: 100 + i, StartNS: start}})
				}
			},
			"freeze": func(rt *rapid.T) {
				m.freeze()
				frozen = true
			},
		})
	})
}

func keys(m map[Gen]proctreeFollowedVal) []Gen {
	out := make([]Gen, 0, len(m))
	for g := range m {
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b Gen) int { return cmp.Or(cmp.Compare(a.TGID, b.TGID), cmp.Compare(a.StartNS, b.StartNS)) })
	return out
}

func clone(m map[Gen]proctreeFollowedVal) map[Gen]proctreeFollowedVal { return maps.Clone(m) }
