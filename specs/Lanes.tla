------------------------------- MODULE Lanes -------------------------------
(* Lanes that come and go during a run (phase 10, contract L1): each runs the test command once per batch, the run
   raises their number while the machine has room and lowers it while the gate is closed.

   A design, not code. Last compared with the code it builds on: 53a413b (internal/sched: sched.go, live.go, gate.go;
   internal/suite: run.go, memo_hook.go).

   Two locks: the scheduler's (Scheduler.mu: line, grants, gate) and the run's (lanes, batches). No step holds both.
   Each action is one hold of one lock, or one step made outside them. What it stands for, or will (T-127, T-128):
     Dispatch            sched.dispatch: the head of the line, if it fits (one grant per step)
     Flip                sched: gate.update after a reading
     OtherEnter, OtherGiveUp, OtherEnd   another run's AdmitGrant, its ctx.Done branch, its Release
     Begin               suite run(): AdmitGrant returned, the first lane starts to open
     Opened, OpenFail    openEnv of a lane returned
     Look                a lane between batches reads the gate (scheduler's lock)
     Choose              the same lane, under the run's lock: retire, end, or take the next batch (planner Next)
     EndBatch, Crash     the test command returned
     Stop                a lane that is opening or working is stopped: the run was cancelled, or no batch is left
     Close               the lane's environment is closed, then a grant goes back (Grant.Release)
     Check, Try, Take    the raiser: is one more wanted (run's lock); the try (scheduler's lock); make it a lane,
                         or give the grant back (run's lock)
     Cancel              cancel or the run's timeout, at any moment
     Finish, End         the parallel part is over: the serial group and reruns; then the run ends
   The first admission is one grant, "base": the stack and one lane. Every other lane has one "extra" grant.

   Bounds: 3 lanes, 4 batches, one other request, at most 3 gate flips, at most 2 faults (a lane that cannot open, a
   batch that crashes).
   Left out: time (how often lanes may open and close while the gate flips), what a reading says and how old it is
   (SchedLive: a try goes through the same checks), lanes that cost different amounts, a capacity that changes, a memo
   planner whose Next makes a lane wait, two runs with lanes at once, lanes on other machines.                    *)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS Lanes, Batches, Raisers,
          Limit,         \* lanes the run may have
          Cap,           \* what the machine has; the stack and each lane cost 1
          OtherCost,
          MaxFlips, MaxFaults,
          Broken         \* "none", or the one guard that is missing

VARIABLES queue, base, extra, other, gate, flips,     \* the scheduler's
          phase, stopped, failed, crashed, faults,    \* the run's
          lane, batch, left, given, done,             \* its lanes and batches
          raiser, kick,                               \* who raises; kick: only for Broken = "batchend"
          opened, jumped, took, slow                  \* ghosts
sched  == <<queue, base, extra, other, gate, flips>>
runv   == <<phase, stopped, failed, crashed, faults>>
work   == <<lane, batch, left, given, done>>
rais   == <<raiser, kick>>
ghosts == <<opened, jumped, took, slow>>
vars   == <<sched, runv, work, rais, ghosts>>

B(x) == Broken = x
BaseCost == CASE base = "full" -> 2 [] base = "stack" -> 1 [] OTHER -> 0
Used == BaseCost + extra + (IF other = "run" THEN OtherCost ELSE 0)
CostOf(q) == CASE q = "run" -> (IF B("split") THEN 1 ELSE 2) [] q = "other" -> OtherCost [] OTHER -> 1
Drop(q) == SelectSeq(queue, LAMBDA x : x # q)
Waiting == \E i \in 1..Len(queue) : queue[i] # "try"

Present == {l \in Lanes : lane[l] # "none"}                                   \* uses the machine
Ready   == {l \in Lanes : lane[l] \in {"open", "sawopen", "sawclosed", "work", "leaving"}}  \* opened, not retired yet
Coming  == {l \in Lanes : lane[l] = "opening"}
Stopping == stopped \/ failed
Min(S) == CHOOSE x \in S : \A y \in S : x <= y

Init == /\ queue = <<"run">> /\ base = "none" /\ extra = 0 /\ other = "idle" /\ gate \in BOOLEAN /\ flips = 0
        /\ phase = "line" /\ stopped = FALSE /\ failed = FALSE /\ crashed = FALSE /\ faults = 0
        /\ lane = [l \in Lanes |-> "none"] /\ batch = [l \in Lanes |-> 0]
        /\ left = Batches /\ given = [b \in Batches |-> 0] /\ done = {}
        /\ raiser = [r \in Raisers |-> "idle"] /\ kick = TRUE
        /\ opened = FALSE /\ jumped = FALSE /\ took = {} /\ slow = FALSE

----------------------------------------------------------------------------- 
\* The scheduler. gate = TRUE: open.
Dispatch ==
  /\ queue # <<>> /\ gate /\ Used + CostOf(Head(queue)) <= Cap
  /\ queue' = Tail(queue)
  /\ CASE Head(queue) = "run"   -> base' = (IF B("split") THEN "stack" ELSE "full") /\ UNCHANGED <<extra, other, raiser, jumped>>
       [] Head(queue) = "lane"  -> base' = "full" /\ UNCHANGED <<extra, other, raiser, jumped>>      \* only "split"
       [] Head(queue) = "other" -> other' = "run" /\ UNCHANGED <<base, extra, raiser, jumped>>
       [] OTHER -> /\ extra' = extra + 1 /\ raiser' = [r \in Raisers |-> IF raiser[r] = "wait" THEN "got" ELSE raiser[r]]
                   /\ jumped' = (jumped \/ Len(queue) > 1) /\ UNCHANGED <<base, other>>               \* only "inline"
  /\ UNCHANGED <<gate, flips, runv, work, kick, opened, took, slow>>

Flip == /\ flips < MaxFlips /\ flips' = flips + 1 /\ gate' = ~gate /\ took' = {}
        /\ UNCHANGED <<queue, base, extra, other, runv, work, rais, opened, jumped, slow>>

OtherEnter == /\ other = "idle" /\ other' = "line" /\ queue' = Append(queue, "other")
              /\ UNCHANGED <<base, extra, gate, flips, runv, work, rais, ghosts>>
OtherGiveUp == /\ other = "line" /\ other' = "done" /\ queue' = Drop("other")
               /\ UNCHANGED <<base, extra, gate, flips, runv, work, rais, ghosts>>
OtherEnd == /\ other = "run" /\ other' = "done"
            /\ UNCHANGED <<queue, base, extra, gate, flips, runv, work, rais, ghosts>>

----------------------------------------------------------------------------- 
\* The run and its lanes.
Begin ==
  /\ phase = "line" /\ ~stopped
  /\ \/ /\ base = "full" /\ phase' = "run" /\ lane' = [lane EXCEPT ![Min(Lanes)] = "opening"] /\ UNCHANGED queue
     \/ /\ base = "stack" /\ ~\E i \in 1..Len(queue) : queue[i] = "lane"                             \* only "split"
        /\ queue' = Append(queue, "lane") /\ UNCHANGED <<phase, lane>>
  /\ UNCHANGED <<base, extra, other, gate, flips, stopped, failed, crashed, faults, batch, left, given, done, rais, ghosts>>

Cancel == /\ phase \in {"line", "run", "serial"} /\ ~stopped /\ stopped' = TRUE
          /\ queue' = SelectSeq(queue, LAMBDA x : x \notin {"run", "lane"})
          /\ UNCHANGED <<base, extra, other, gate, flips, phase, failed, crashed, faults, work, rais, ghosts>>

Opened(l) == /\ lane[l] = "opening" /\ lane' = [lane EXCEPT ![l] = "open"] /\ opened' = TRUE
             /\ UNCHANGED <<sched, runv, batch, left, given, done, rais, jumped, took, slow>>

\* The run fails only when there is nobody else who could take the batches. A cancelled run ends as cancelled (run.go: the
\* verdict looks at the cancel first).
OpenFail(l) ==
  /\ lane[l] = "opening" /\ faults < MaxFaults /\ faults' = faults + 1
  /\ failed' = (failed \/ (~Stopping /\ left # {} /\ (Ready \cup Coming) \ {l} = {}))
  /\ lane' = [lane EXCEPT ![l] = IF B("keepfail") /\ extra > 0 THEN "none" ELSE "closing"]
  /\ UNCHANGED <<sched, phase, stopped, crashed, batch, left, given, done, rais, ghosts>>

Look(l) == /\ lane[l] = "open" /\ lane' = [lane EXCEPT ![l] = IF gate THEN "sawopen" ELSE "sawclosed"]
           /\ UNCHANGED <<sched, runv, batch, left, given, done, rais, ghosts>>

\* "Am I the last" and retiring are one step, and only lanes that have opened count.
Others(l) == (IF B("countopening") THEN Ready \cup Coming ELSE Ready) \ {l}
TakeBatch(l) ==
  LET b == Min(left) IN
  /\ lane' = [lane EXCEPT ![l] = "work"] /\ batch' = [batch EXCEPT ![l] = b]
  /\ left' = left \ {b} /\ given' = [given EXCEPT ![b] = @ + 1]
  /\ took' = IF gate THEN took ELSE took \cup {l}
  /\ slow' = (slow \/ (~gate /\ l \in took /\ Ready \ {l} # {}))
Choose(l) ==
  /\ lane[l] \in {"sawopen", "sawclosed"}
  /\ IF Stopping \/ left = {} THEN lane' = [lane EXCEPT ![l] = "closing"] /\ UNCHANGED <<batch, left, given, took, slow>>
     ELSE IF lane[l] = "sawclosed" /\ Others(l) # {} /\ ~B("nobrake")
     THEN lane' = [lane EXCEPT ![l] = IF B("twostep") THEN "leaving" ELSE "closing"] /\ UNCHANGED <<batch, left, given, took, slow>>
     ELSE TakeBatch(l)
  /\ UNCHANGED <<sched, runv, done, rais, opened, jumped>>
Leave(l) == /\ lane[l] = "leaving" /\ lane' = [lane EXCEPT ![l] = "closing"]                           \* only "twostep"
            /\ UNCHANGED <<sched, runv, batch, left, given, done, rais, ghosts>>

\* "leaving" (only "twostep"): it has decided to retire and the others do not know it yet.
\* Only "handback": a lane that will retire puts its batch back.
HandBack(l) == B("handback") /\ ~gate /\ Ready \ {l} # {}
EndBatch(l) == /\ lane[l] = "work" /\ lane' = [lane EXCEPT ![l] = "open"] /\ batch' = [batch EXCEPT ![l] = 0]
               /\ done' = done \cup {batch[l]} /\ left' = (IF HandBack(l) THEN left \cup {batch[l]} ELSE left)
               /\ kick' = TRUE
               /\ UNCHANGED <<sched, runv, given, raiser, ghosts>>

\* The run has failed; the other lanes go on. With none left the run ends and the rest is not run.
Crash(l) == /\ lane[l] = "work" /\ faults < MaxFaults /\ faults' = faults + 1 /\ crashed' = TRUE
            /\ stopped' = (stopped \/ (Ready \cup Coming) \ {l} = {})
            /\ lane' = [lane EXCEPT ![l] = "closing"] /\ batch' = [batch EXCEPT ![l] = 0] /\ done' = done \cup {batch[l]}
            /\ UNCHANGED <<sched, phase, failed, left, given, rais, ghosts>>

Stop(l) == /\ \/ lane[l] = "opening" /\ (Stopping \/ left = {})
              \/ lane[l] = "work" /\ Stopping
           /\ lane' = [lane EXCEPT ![l] = "closing"] /\ batch' = [batch EXCEPT ![l] = 0]
           /\ UNCHANGED <<sched, runv, left, given, done, rais, ghosts>>

\* Every lane costs the same, so a lane gives back an extra grant while there is one; the base stays until the run ends.
Close(l) ==
  /\ lane[l] = "closing" /\ lane' = [lane EXCEPT ![l] = "none"]
  /\ IF B("baseleaves") /\ l = Min(Lanes) THEN base' = "none" /\ UNCHANGED extra
     ELSE IF Present # {l} THEN extra' = extra - 1 /\ UNCHANGED base
     ELSE UNCHANGED <<base, extra>>
  /\ UNCHANGED <<queue, other, gate, flips, runv, batch, left, given, done, rais, ghosts>>

Finish == /\ phase = "run" /\ Present = {} /\ (left = {} \/ Stopping)
          /\ B("nojoin") \/ \A r \in Raisers : raiser[r] = "idle"          \* the raiser has stopped
          /\ phase' = "serial"
          /\ UNCHANGED <<sched, stopped, failed, crashed, faults, work, rais, ghosts>>
End == /\ \/ phase = "serial"
          \/ phase = "line" /\ stopped                \* cancelled in the line, or just after its grant
       /\ phase' = "ended" /\ base' = "none"
       /\ UNCHANGED <<queue, extra, other, gate, flips, stopped, failed, crashed, faults, work, rais, ghosts>>

----------------------------------------------------------------------------- 
\* The raiser: one at a time, on its own timer.
Check(r) == /\ raiser[r] = "idle" /\ phase = "run" /\ ~Stopping /\ left # {} /\ Cardinality(Present) < Limit
            /\ B("batchend") => kick
            /\ kick' = (IF B("batchend") THEN FALSE ELSE kick)
            /\ raiser' = [raiser EXCEPT ![r] = "try"]
            /\ UNCHANGED <<sched, runv, work, ghosts>>

Try(r) == /\ raiser[r] = "try"
          /\ IF B("inline") THEN /\ queue' = Append(queue, "try") /\ raiser' = [raiser EXCEPT ![r] = "wait"]
                                 /\ UNCHANGED <<extra, jumped>>
             ELSE /\ UNCHANGED queue
                  /\ IF gate /\ Used + 1 <= Cap /\ (queue = <<>> \/ B("jump"))
                     THEN extra' = extra + 1 /\ raiser' = [raiser EXCEPT ![r] = "got"] /\ jumped' = (jumped \/ queue # <<>>)
                     ELSE raiser' = [raiser EXCEPT ![r] = "idle"] /\ UNCHANGED <<extra, jumped>>
          /\ UNCHANGED <<base, other, gate, flips, runv, work, kick, opened, took, slow>>

Unwait(r) == /\ raiser[r] = "wait" /\ (Stopping \/ left = {})                                         \* only "inline"
             /\ raiser' = [raiser EXCEPT ![r] = "idle"] /\ queue' = Drop("try")
             /\ UNCHANGED <<base, extra, other, gate, flips, runv, work, kick, ghosts>>

Late == phase # "run" \/ Stopping \/ left = {}
Keep == (B("keeplate") /\ ~Stopping) \/ (B("keepcancel") /\ Stopping)
Take(r) == /\ raiser[r] = "got" /\ raiser' = [raiser EXCEPT ![r] = "idle"]
           /\ LET free == {l \in Lanes : lane[l] = "none"} IN
              IF Late \/ free = {}
              THEN extra' = (IF Keep THEN extra ELSE extra - 1) /\ UNCHANGED lane
              ELSE lane' = [lane EXCEPT ![Min(free)] = "opening"] /\ UNCHANGED extra
           /\ UNCHANGED <<queue, base, other, gate, flips, runv, batch, left, given, done, kick, ghosts>>

----------------------------------------------------------------------------- 
LaneStep(l) == Opened(l) \/ OpenFail(l) \/ Look(l) \/ Choose(l) \/ Leave(l) \/ Stop(l) \/ Close(l)
RaiserStep(r) == Check(r) \/ Try(r) \/ Unwait(r) \/ Take(r)
Next == \/ Dispatch \/ Flip \/ OtherEnter \/ OtherGiveUp \/ OtherEnd \/ Begin \/ Cancel \/ Finish \/ End
        \/ \E l \in Lanes : LaneStep(l) \/ EndBatch(l) \/ Crash(l)
        \/ \E r \in Raisers : RaiserStep(r)

\* Nothing is fair about Flip, OtherEnter, OtherGiveUp, Cancel and the faults: they may never happen.
FairBase == /\ WF_vars(Dispatch) /\ WF_vars(OtherEnd) /\ WF_vars(Begin) /\ WF_vars(Finish) /\ WF_vars(End)
            /\ \A l \in Lanes : WF_vars(LaneStep(l))
            /\ \A r \in Raisers : WF_vars(RaiserStep(r))
Spec == Init /\ [][Next]_vars /\ FairBase /\ \A l \in Lanes : WF_vars(EndBatch(l))
\* A batch may take as long as it likes (one slow test): raising must not need the end of a batch.
SpecLong == Init /\ [][Next]_vars /\ FairBase

-----------------------------------------------------------------------------
\* P1. Every test runs exactly once: no batch is given to two lanes, and a run that passes has the end of all of them.
P1_Once == /\ \A b \in Batches : given[b] <= 1
           /\ (phase = "ended" /\ ~Stopping /\ ~crashed) => done = Batches
\* P2. While a batch is left the run has a lane.
P2_HasLane == (phase = "run" /\ left # {} /\ ~Stopping) => Present # {}
\* P3. When the run has ended no grant of it is held.
P3_NoGrant == phase = "ended" => base = "none" /\ extra = 0
\* P4. A try is never granted while another request waits ...
P4_NoJump == ~jumped
\* ... and a waiting request starts (or gives up) once what is running ends, if the gate is open in the end.
P4_Served == <>[]gate => (other = "line" ~> other # "line")
\* P5. Once the gate closes, no lane takes a second batch while another one is open: down to one lane ...
P5_Brakes == ~slow
\* ... and a run that was granted anything still ends, however long the gate stays closed ...
P5_Ends == base # "none" ~> phase = "ended"
\* ... and with the gate open for good, nobody else there and batches left, it reaches its limit (SpecLong).
Reached == Cardinality(Present) = Limit \/ left = {} \/ Stopping \/ phase \notin {"line", "run"}
P5_Raises == <>[](gate /\ other \in {"idle", "done"}) => <>Reached
\* P6. What runs is covered: the stack and one lane by the base until the run ends, every other lane by an extra grant.
InHand == Cardinality({r \in Raisers : raiser[r] = "got"})
P6_Covered == phase \in {"run", "serial"} => base = "full" /\ Cardinality(Present) <= 1 + extra - InHand
\* P7. The run never holds more lanes than its limit.
P7_Limit == extra + 1 <= Limit
\* P8. A lane that cannot open never fails a run in which another one has opened.
P8_NeverFails == failed => ~opened \/ crashed
=============================================================================
