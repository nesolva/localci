package sched

// MemoryUnknown reports whether the scheduler starts work one at a time because the machine's memory is not known:
// it was asked to (WithMemoryUnknown), the gate is on and no reading has given the machine's memory since. With the
// gate on warn or off, or once the memory is read, it is false: callers that size work by the machine then have a
// memory to go by (or, for a hand-set 0, no limit).
func (s *Scheduler) MemoryUnknown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gating() && s.live.memoryUnknown && !s.limits().memoryKnown
}
