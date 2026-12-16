package sched

import "fmt"

// The Docker condition: a request that costs Docker memory starts only if the Docker VM has room for it as it is now.
//
// The room is the VM's total, less what every live container uses (localci's own and anyone else's, as the daemon
// reports it), less a reserve the VM keeps, less what running work has reserved and its containers have not yet used.
// A container that localci labelled counts as observed: its memory is already in what the VM uses, so the reservation
// of the work that runs is lowered by it. The rest of what a suite starts carries no label and cannot be told from
// anybody's container, so its reservation counts in full. That overcounts a suite whose containers are not labelled
// (their memory counts once as used and once as reserved): a stack may wait for another that would have fitted.
//
// Labelled memory is not attributed to a run, because a request does not say which run it is for: it lowers the sum of
// the reservations as a whole. That can undercount, which the ceiling (what localci holds, against the VM's size)
// still bounds: a leftover labelled container of an earlier run, or of another localci on the same daemon, lowers the
// reservations of runs that have not materialized; and a run that uses more than it reserved hides another's unused
// reservation.
//
// Only a request with a Docker cost is held. The scheduler asks Docker for a request at the head of the line that has
// one, and for work that will count Docker stacks (see readsDocker).
// Without Docker on the machine the condition does not apply. When Docker should answer and does not, Docker work
// starts one at a time; work that needs no Docker is not held.

// wantsDocker reports whether the head of the line needs the Docker figures. Admission is strictly in order, so a
// request that is not at the head is not decided on them yet.
func (s *Scheduler) wantsDocker() bool { return len(s.queue) > 0 && s.queue[0].docker > 0 }

// dockerAlone says whether w asks for more Docker memory than the VM may be given to localci.
func dockerAlone(w *waiter, lim limits) (bool, string) {
	if w.docker > 0 && lim.dockerOK && w.docker > lim.dockerCeil {
		return true, fmt.Sprintf("runs alone: needs %s of Docker memory, Docker has %s", gib(w.docker), gib(lim.dockerCeil))
	}
	return false, ""
}

// dockerHold is the Docker condition for a request that fits the VM; held is what the running work of every localci
// on the machine has reserved of it. The caller holds mu.
func (s *Scheduler) dockerHold(w *waiter, lim limits, held uint64) hold {
	if w.docker == 0 {
		return hold{}
	}
	if lim.dockerDown {
		if held > 0 {
			return hold{WhyProbe, "Docker could not be read, so Docker work starts one at a time"}
		}
		return hold{}
	}
	if !lim.dockerOK {
		return hold{}
	}
	if satAdd(held, w.docker) > lim.dockerCeil {
		return hold{WhyMemory, fmt.Sprintf("needs %s of Docker memory, localci holds %s of the %s it may use", gib(w.docker), gib(held), gib(lim.dockerCeil))}
	}
	unused := satSub(held, lim.dockerLocalci) // reserved by running work and not seen in a container yet
	if satAdd(w.docker, lim.dockerReserve, unused) > lim.dockerFree {
		return hold{WhyMemory, fmt.Sprintf("needs %s of Docker memory, %s is free less %s kept back and %s that running work has yet to use",
			gib(w.docker), gib(lim.dockerFree), gib(lim.dockerReserve), gib(unused))}
	}
	return hold{}
}
