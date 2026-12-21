package suite

// The shape of a run's shard count: its mode and the limits on it. `fast` plans as the machine allows and, where lanes
// move, raises them up to the limit; `slow` starts one lane, never has more than a quarter of the CPUs and runs its
// processes at low priority, for someone working on the machine meanwhile. A limit is a number of shards, workers'
// included; the lowest of `capacity.max_shards`, the suite's `max_shards` and `run --max-shards` wins, 0 is none.

const (
	ModeFast = "fast"
	ModeSlow = "slow"

	// LimitMaxShards and LimitSlow are what `limited_by` of run.planned says when a limit lowered the count.
	LimitMaxShards = "max_shards"
	LimitSlow      = "slow"
)

// ValidMode says whether m is a mode, "" being the default.
func ValidMode(m string) bool { return m == "" || m == ModeFast || m == ModeSlow }

// limits are what bounds a run's shards, worked out once at the start of its plan.
type limits struct {
	slow  bool
	limit int    // the most shards, 0 = none
	by    string // what set limit
	start int    // how many shards the plan starts with: limit, or 1 for a slow run whose lanes move
}

// slowLimit is the shards a slow run may have on a machine of cpus CPUs.
func slowLimit(cpus int) int { return max(1, cpus/4) }

// lowestLimit is the lowest of the limits set, or 0.
func lowestLimit(ns ...int) int {
	low := 0
	for _, n := range ns {
		if n > 0 && (low == 0 || n < low) {
			low = n
		}
	}
	return low
}

// workOutLimits sets ex.lim. canMove says whether the run's lanes can follow the machine (see mayMove), which makes
// a slow run start with one.
func (ex *execution) workOutLimits(canMove bool) {
	mode := ex.suite.Mode
	if m := ex.j.req.Mode; m != "" {
		mode = m
	}
	l := limits{slow: mode == ModeSlow}
	l.limit = lowestLimit(ex.r.d.MaxShards, ex.suite.MaxShards, ex.j.req.MaxShards)
	if l.limit > 0 {
		l.by = LimitMaxShards
	}
	if l.slow {
		if s := slowLimit(ex.r.d.Sched.Capacity().CPUs); l.limit == 0 || s < l.limit {
			l.limit, l.by = s, LimitSlow
		}
	}
	l.start = l.limit
	if l.slow && canMove {
		l.start = 1
	}
	ex.lim = l
}

// capCount lowers a shard count the plan chose to what the limits allow and says so in limited_by.
func (ex *execution) capCount(n int) int {
	if l := ex.lim; l.start > 0 && n > l.start {
		ex.limitedBy = l.heldBy()
		return l.start
	}
	return n
}

// heldBy is what keeps the plan to l.start shards.
func (l limits) heldBy() string {
	if l.start < l.limit { // a slow run that starts with one lane is held by its mode, not by the limit
		return LimitSlow
	}
	return l.by
}

// mayMove says, before the plan is laid out, whether the lanes of this run can follow the machine: the part of
// laneMode that does not need the layout.
func (ex *execution) mayMove(remoteN int) bool {
	return ex.suite.Shards == 0 && !ex.suite.Exclusive && remoteN == 0 && ex.r.d.Sched.Stats().Gating
}

// slowNice is how much nicer than the rest of the machine the processes of a slow run are.
const slowNice = 10

// nice is the niceness the run's processes (its stack and its test commands) get.
func (ex *execution) nice() int {
	if ex.lim.slow {
		return slowNice
	}
	return 0
}
