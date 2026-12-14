package profile

import (
	"testing"

	gpprof "github.com/google/pprof/profile"
)

func followFixture(period int64, rows ...struct {
	pid  string
	user bool
	ns   int64
}) *gpprof.Profile {
	user := &gpprof.Location{ID: 1, Address: 0x401000}
	kernel := &gpprof.Location{ID: 2, Address: 0xffffffff81000000}
	p := &gpprof.Profile{Period: period}
	for _, r := range rows {
		s := &gpprof.Sample{Value: []int64{r.ns}, Label: map[string][]string{"pid": {r.pid}, "comm": {"sh"}}}
		if r.user {
			s.Location = []*gpprof.Location{user}
		} else {
			s.Location = []*gpprof.Location{kernel}
		}
		p.Sample = append(p.Sample, s)
	}
	return p
}

type row = struct {
	pid  string
	user bool
	ns   int64
}

const tick = 10_000_000

// One heavy row without a user stack is most of the CPU, however many light
// rows have one.
func TestUserStackCheckWeighsRowsByValue(t *testing.T) {
	rows := []row{{"7", false, 80 * tick}}
	for range 100 {
		rows = append(rows, row{"7", true, tick})
	}
	if err := checkFollowedUserStacks(followFixture(tick, rows...), "7"); err == nil {
		t.Fatal("a heavy row with no user stack passed")
	}
}

func TestUserStackCheckNeedsSomeUserStack(t *testing.T) {
	if err := checkFollowedUserStacks(followFixture(tick, row{"7", false, tick}), "7"); err == nil {
		t.Fatal("a capture with no user location passed")
	}
}

func TestUserStackCheckNeedsFollowedSamples(t *testing.T) {
	if err := checkFollowedUserStacks(followFixture(tick, row{"8", true, tick}), "7"); err == nil {
		t.Fatal("a capture with no sample of the followed pid passed")
	}
}

// One tick out of many without a user stack is tolerated; other pids are
// not counted.
func TestUserStackCheckToleratesOneTick(t *testing.T) {
	rows := []row{{"7", false, tick}, {"8", false, 500 * tick}}
	for range 115 {
		rows = append(rows, row{"7", true, tick})
	}
	if err := checkFollowedUserStacks(followFixture(tick, rows...), "7"); err != nil {
		t.Fatal(err)
	}
}
