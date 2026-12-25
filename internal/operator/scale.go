package operator

import (
	"math"
	"time"
)

const (
	// assumedBoot stands for the boot time until one pod has been measured.
	assumedBoot = 10 * time.Second

	// bootMargin covers claims that come in bursts and not evenly.
	bootMargin = 1.5

	// shrinkAfter is how long a pool keeps the size its last peak needed. A
	// warm pod costs memory, and a missing one costs every job a boot.
	shrinkAfter = 5 * time.Minute
)

// load is what the checks service asks of one pool.
type load struct {
	waiting         int
	claimsPerSecond float64
}

type need struct {
	at   time.Time
	pods int
}

// scaler sizes one pool. Its zero value is ready to use.
type scaler struct {
	needs []need // of the last shrinkAfter, oldest first
}

// size returns how many warm pods the pool should hold: one for each waiting
// job, and one for each claim expected while a replacement boots. It grows at
// once and shrinks to the highest need of the last shrinkAfter. l is nil when
// the demand is unknown, and the pool then keeps its size.
func (s *scaler) size(now time.Time, spec PoolSpec, c census, l *load) int {
	if s.needs == nil {
		// After a restart of the operator, what runs is all it knows of the
		// last peak.
		s.needs = []need{{now, c.warm}}
	}
	pods := c.warm
	if l != nil {
		pods = l.waiting + int(math.Ceil(l.claimsPerSecond*c.boot.Seconds()*bootMargin))
	}
	kept := s.needs[:0]
	for _, n := range append(s.needs, need{now, pods}) {
		if now.Sub(n.at) < shrinkAfter {
			kept = append(kept, n)
			pods = max(pods, n.pods)
		}
	}
	s.needs = kept
	// Max wins over Min: claimed pods hold the same memory as warm ones.
	return max(0, min(max(pods, spec.Min), spec.Max-c.claimed))
}
