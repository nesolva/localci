package shard

// LevelTenant is the isolation level where every shard runs against one shared stack and one shared database,
// each in a tenant its own flow made (see the roadmap's Contracts).
const LevelTenant = "tenant"

// StackShare is the share of a shard's memory that belongs to the stack rather than to the test process, used
// while the two were never measured apart (see Cost.Split): with tenant isolation the stack is paid once for the
// whole run (see DemandOf).
const StackShare = 0.5

// LaneFloorMilli is the least a lane on a shared stack is taken for, in thousandths of a CPU. A shard with a stack of
// its own is never taken for less than one CPU.
const LaneFloorMilli = 250

// Split is a shard's cost measured in its two parts: the stack it runs against and its lane, the test process on it.
// The zero Split is a cost that was never measured apart.
type Split struct {
	StackMilli  int    // the stack's CPU, in thousandths
	StackMemory uint64 // the stack's memory in bytes; 0 = not measured apart
	LaneMilli   int    // the lane's CPU, in thousandths
}
