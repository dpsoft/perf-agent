// Package gpuquota decides which followed workers may activate GPU
// profiling under --gpu-max-workers, and accounts for every decision.
//
// A worker in grant mode asks before it loads CUPTI and stays dormant for
// life unless it hears 'G'. The Ledger is the one place that decides: it
// keeps candidates (live lifetimes that asked, or were found running at
// startup) and charges (the candidates holding a slot), releases a lifetime
// only on confirmed death, and never issues more grants than the limit allows.
package gpuquota

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Limit is the configured cap: a fixed count, or a percentage of the live
// candidates clamped to [Min, Max]. Exactly one of Count and Percent is set.
type Limit struct {
	Count   int
	Percent int
	Min     int
	Max     int // 0 means no upper bound
}

// Target is how many charges the limit allows with live candidates.
func (l Limit) Target(live int) int {
	if l.Count > 0 {
		return l.Count
	}
	t := ceilPercent(l.Percent, live)
	if t < l.Min {
		t = l.Min
	}
	if l.Max > 0 && t > l.Max {
		t = l.Max
	}
	return t
}

// ceilPercent is ceil(p*live/100) without overflowing for any int live.
func ceilPercent(p, live int) int {
	if live <= 0 || p <= 0 {
		return 0
	}
	// live = 100q + r, so p*live/100 = p*q + p*r/100, and p*r < 10^4.
	q, r := live/100, live%100
	whole := p * q
	if q > 0 && whole/q != p { // overflow: the target is "everyone"
		return math.MaxInt
	}
	extra := (p*r + 99) / 100
	if whole > math.MaxInt-extra {
		return math.MaxInt
	}
	return whole + extra
}

func (l Limit) String() string {
	if l.Count > 0 {
		return "count " + strconv.Itoa(l.Count)
	}
	maxs := "none"
	if l.Max > 0 {
		maxs = strconv.Itoa(l.Max)
	}
	return fmt.Sprintf("percent %d (%d,%s)", l.Percent, l.Min, maxs)
}

// ParseLimit reads --gpu-max-workers ("N" or "P%") with its
// --gpu-max-workers-min and --gpu-max-workers-max (0 means unset).
func ParseLimit(spec string, minN, maxN int) (Limit, error) {
	s := strings.TrimSpace(spec)
	if minN < 0 || maxN < 0 {
		return Limit{}, errors.New("--gpu-max-workers-min and --gpu-max-workers-max must not be negative")
	}
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		p, err := strconv.Atoi(pct)
		if err != nil {
			return Limit{}, fmt.Errorf("--gpu-max-workers: want N or P%%, got %q", spec)
		}
		if p < 1 || p > 100 {
			return Limit{}, errors.New("--gpu-max-workers percentage must be between 1 and 100")
		}
		if maxN > 0 && minN > maxN {
			return Limit{}, errors.New("--gpu-max-workers-min is greater than --gpu-max-workers-max")
		}
		return Limit{Percent: p, Min: minN, Max: maxN}, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return Limit{}, fmt.Errorf("--gpu-max-workers: want N or P%%, got %q", spec)
	}
	if n < 1 {
		return Limit{}, errors.New("--gpu-max-workers must be at least 1")
	}
	if minN != 0 || maxN != 0 {
		return Limit{}, errors.New("--gpu-max-workers-min and --gpu-max-workers-max need a percentage")
	}
	return Limit{Count: n}, nil
}
