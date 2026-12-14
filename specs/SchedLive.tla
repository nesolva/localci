----------------------------- MODULE SchedLive -----------------------------
(* How localci's scheduler decides with a live reading of the machine (gate `on`).

   Last compared with the code: b5be221 (internal/sched: sched.go, live.go; internal/suite/env.go: memWatch).

   Memory only. One line of requests, a reading of the machine that takes several steps and is made without the
   scheduler's lock, running work that reports what it holds, and foreign work that localci does not control.

   Each action is one hold of Scheduler.mu, or one step made outside it:
     Enter, Cancel     AdmitGrant: append to the queue; the ctx.Done branch
     Release           Grant.Release -> release
     Change            the process tree of a grant grows or shrinks (no code)
     Observe           memWatch.tell -> Grant.Observe
     Foreign           other programs take or free memory (no code)
     PumpStart         pump: does anyone need a reading
     ReadBegin         refresh, first hold of mu: still fresh, or pending := observed
     Probe             refresh: probe.Read, no lock held
     Publish           refresh, second hold of mu: take, counted := pending
     Dispatch          dispatch (one grant per step) and, at its end, watch
     Expire            two seconds pass: the reading is no longer fresh
   Callers' pumps are one process "C" (it runs while somebody owes a pump); the loop is "L".

   Left out: CPUs, Docker, the gate's signals and its hysteresis, ModeWarn, the user's memory limit, a probe that never
   returns (b5be221 records it as a failed reading after 5 s: the model's failed reading), and two loops overlapping
   for a moment after a stop. Assumed, for Served only: a pump is not for ever too late for its own reading (strong
   fairness on a dispatch made while the reading is fresh).                                                    *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS Reqs, Cost, Total, Reserve, MaxForeign,
          CanShrink,      \* TRUE: a tree may give memory back while it runs, as real ones do
          CanFail,        \* TRUE: a reading may fail
          NoPending,      \* broken: credit what is observed when the reading ends, not when it began
          NoUnused,       \* broken: do not hold back what is reserved and not yet used
          IgnoreFailed,   \* broken: a failed reading limits nothing
          NoLoop,         \* broken: no timer, only callers look at the line
          Backfill,       \* broken: anyone in the line that fits may start
          NoCeiling,      \* broken: no limit on what localci holds in all, only the live fit
          NoAlone,        \* broken: others may join a request that runs alone
          Track           \* FALSE: work never reports and never grows (smaller model, for liveness)

VARIABLES queue, run, act, obs, pend, cnt, foreign, last, snap, fresh, lock, pc, owed, loop, over, blind
vars == <<queue, run, act, obs, pend, cnt, foreign, last, snap, fresh, lock, pc, owed, loop, over, blind>>

CostDef == [r \in Reqs |-> CASE r = "big" -> 5 [] r = "z" -> 0 [] r = "b" -> 1 [] OTHER -> 2]   \* "big" is larger than the machine

Min(a, b) == IF a < b THEN a ELSE b
Max(a, b) == IF a > b THEN a ELSE b
RECURSIVE Sum(_, _)
Sum(f, S) == IF S = {} THEN 0 ELSE LET x == CHOOSE y \in S : TRUE IN f[x] + Sum(f, S \ {x})

Ceil == Total - Reserve
Oversized(r) == Cost[r] > Ceil
Held == [r \in Reqs |-> Min(Cost[r], Ceil)]              \* cut: what a grant holds
InQueue(r) == \E i \in 1..Len(queue) : queue[i] = r
Zero == [r \in Reqs |-> 0]
NoRead == [avail |-> 0, f |-> 0, fail |-> FALSE]

Init == /\ queue = <<>> /\ run = {} /\ act = Zero /\ obs = Zero /\ pend = Zero /\ cnt = Zero
        /\ foreign = 0 /\ last = NoRead /\ snap = NoRead /\ fresh = FALSE /\ lock = "none"
        /\ pc = [p \in {"C", "L"} |-> "idle"] /\ owed = FALSE /\ loop = FALSE /\ over = FALSE /\ blind = FALSE

Enter(r) == /\ ~InQueue(r) /\ r \notin run
            /\ queue' = Append(queue, r) /\ owed' = TRUE
            /\ UNCHANGED <<run, act, obs, pend, cnt, foreign, last, snap, fresh, lock, pc, loop, over, blind>>

Cancel(r) == /\ InQueue(r)
             /\ queue' = SelectSeq(queue, LAMBDA x : x # r) /\ owed' = TRUE
             /\ UNCHANGED <<run, act, obs, pend, cnt, foreign, last, snap, fresh, lock, pc, loop, over, blind>>

Release(r) == /\ r \in run
              /\ run' = run \ {r} /\ owed' = TRUE
              /\ act' = [act EXCEPT ![r] = 0] /\ obs' = [obs EXCEPT ![r] = 0]
              /\ pend' = [pend EXCEPT ![r] = 0] /\ cnt' = [cnt EXCEPT ![r] = 0]
              /\ UNCHANGED <<queue, foreign, last, snap, fresh, lock, pc, loop, over, blind>>

Change(r, n) == /\ Track /\ r \in run /\ n # act[r] /\ (n > act[r] \/ CanShrink)
                /\ act' = [act EXCEPT ![r] = n]
                /\ UNCHANGED <<queue, run, obs, pend, cnt, foreign, last, snap, fresh, lock, pc, owed, loop, over, blind>>

Observe(r) == /\ r \in run /\ obs[r] # act[r]
              /\ obs' = [obs EXCEPT ![r] = act[r]]
              /\ pend' = [pend EXCEPT ![r] = Min(@, act[r])]
              /\ cnt' = [cnt EXCEPT ![r] = Min(@, act[r])]
              /\ UNCHANGED <<queue, run, act, foreign, last, snap, fresh, lock, pc, owed, loop, over, blind>>

Foreign(n) == /\ n # foreign /\ foreign' = n
              /\ UNCHANGED <<queue, run, act, obs, pend, cnt, last, snap, fresh, lock, pc, owed, loop, over, blind>>

PumpStart(p) ==
  /\ pc[p] = "idle"
  /\ IF p = "C" THEN owed ELSE loop /\ ~NoLoop
  /\ owed' = IF p = "C" THEN FALSE ELSE owed
  /\ pc' = [pc EXCEPT ![p] = IF queue # <<>> \/ (p = "L" /\ run # {}) THEN "read" ELSE "disp"]
  /\ UNCHANGED <<queue, run, act, obs, pend, cnt, foreign, last, snap, fresh, lock, loop, over, blind>>

ReadBegin(p) ==
  /\ pc[p] = "read" /\ lock = "none"
  /\ IF fresh THEN pc' = [pc EXCEPT ![p] = "disp"] /\ UNCHANGED <<lock, pend>>
              ELSE pc' = [pc EXCEPT ![p] = "probe"] /\ lock' = p /\ pend' = [r \in Reqs |-> IF r \in run THEN obs[r] ELSE pend[r]]
  /\ UNCHANGED <<queue, run, act, obs, cnt, foreign, last, snap, fresh, owed, loop, over, blind>>

Probe(p, fail) ==
  /\ pc[p] = "probe" /\ (fail => CanFail)
  /\ snap' = [avail |-> Max(0, Total - foreign - Sum(act, run)), f |-> foreign, fail |-> fail]
  /\ pc' = [pc EXCEPT ![p] = "publish"]
  /\ UNCHANGED <<queue, run, act, obs, pend, cnt, foreign, last, fresh, lock, owed, loop, over, blind>>

Publish(p) ==
  /\ pc[p] = "publish"
  /\ last' = snap /\ snap' = NoRead /\ fresh' = TRUE /\ lock' = "none"
  /\ cnt' = [r \in Reqs |-> IF r \in run THEN (IF NoPending THEN obs[r] ELSE pend[r]) ELSE 0]
  /\ pc' = [pc EXCEPT ![p] = "disp"]
  /\ UNCHANGED <<queue, run, act, obs, pend, foreign, owed, loop, over, blind>>

\* Time may pass at any step: dispatch looks at the reading's age itself (sched.go:336) and grants nothing on an old one.
Expire == /\ fresh
          /\ fresh' = FALSE
          /\ UNCHANGED <<queue, run, act, obs, pend, cnt, foreign, last, snap, lock, pc, owed, loop, over, blind>>

Unused == Sum([r \in Reqs |-> IF NoUnused THEN 0 ELSE Held[r] - Min(cnt[r], Held[r])], run)
Alone == \E r \in run : Oversized(r)
\* decide and fit. A failed reading has no figures: only the one-at-a-time rule and the ceiling are left.
MayStart(r) ==
  /\ ~Alone \/ NoAlone
  /\ (last.fail /\ ~IgnoreFailed) => run = {}
  /\ IF Oversized(r) THEN run = {} /\ (~last.fail => last.avail >= Reserve)
     ELSE /\ NoCeiling \/ Sum(Held, run) + Held[r] <= Ceil
          /\ ~last.fail => Held[r] + Reserve + Unused <= last.avail

Start(r) ==
  /\ queue' = SelectSeq(queue, LAMBDA x : x # r)
  /\ run' = run \cup {r}
  \* ghosts: what is promised at the moment of the grant, by what the machine held when it was read
  /\ over' = (over \/ (~last.fail /\ ~Oversized(r) /\ last.f + Sum(Held, run) + Held[r] > Ceil))
  /\ blind' = (blind \/ (last.fail /\ run # {}))

Dispatch(p) ==
  /\ pc[p] = "disp"
  /\ \/ /\ fresh /\ queue # <<>>
        /\ \/ MayStart(queue[1]) /\ Start(queue[1])
           \/ Backfill /\ \E i \in 2..Len(queue) : MayStart(queue[i]) /\ Start(queue[i])
        /\ UNCHANGED <<pc, loop>>
     \/ /\ ~(fresh /\ queue # <<>> /\ MayStart(queue[1]))
        /\ pc' = [pc EXCEPT ![p] = "idle"]
        /\ loop' = (queue # <<>> \/ run # {})
        /\ UNCHANGED <<queue, run, over, blind>>
  /\ UNCHANGED <<act, obs, pend, cnt, foreign, last, snap, fresh, lock, owed>>

Pumps == {"C", "L"}
Next == \/ \E r \in Reqs : Enter(r) \/ Cancel(r) \/ Release(r) \/ Observe(r) \/ \E n \in 0..Held[r] : Change(r, n)
        \/ \E n \in 0..MaxForeign : Foreign(n)
        \/ \E p \in Pumps : PumpStart(p) \/ ReadBegin(p) \/ Publish(p) \/ Dispatch(p) \/ \E f \in BOOLEAN : Probe(p, f)
        \/ Expire

Fair == /\ \A p \in Pumps : /\ WF_vars(PumpStart(p)) /\ SF_vars(ReadBegin(p)) /\ WF_vars(\E f \in BOOLEAN : Probe(p, f))
                            /\ WF_vars(Publish(p)) /\ WF_vars(Dispatch(p))
                            \* a reading takes milliseconds and lives two seconds: a pump is not always too late for its own
                            /\ SF_vars(fresh /\ Dispatch(p))
        /\ WF_vars(Expire)
        /\ \A r \in Reqs : WF_vars(Release(r))
Spec == Init /\ [][Next]_vars /\ Fair

-----------------------------------------------------------------------------
\* S1. What localci holds never passes the machine's memory less the reserve.
CeilingHolds == Sum(Held, run) <= Ceil
\* S2. When a request starts, it, everything running at its full cost and the foreign memory fit, with the reserve free.
FitsWhenGranted == ~over
\* S3. After a failed reading work starts one at a time.
OneAtATime == ~blind
\* S4. A request larger than the machine runs alone.
OversizedAlone == Alone => Cardinality(run) = 1
\* S5. Once foreign work is gone, whoever waits starts (or gives up), whatever its size and however many small ones come.
Served == \A r \in Reqs : (<>[](foreign = 0)) => (InQueue(r) ~> (~InQueue(r)))
=============================================================================
