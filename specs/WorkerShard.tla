---------------------------- MODULE WorkerShard ----------------------------
(***************************************************************************)
(* How a run hands a shard to a worker on another machine, notices that    *)
(* the worker is gone, and takes the shard back.                           *)
(*                                                                         *)
(* Last compared with the code: 0cd031e (b5be221 changes none of the files *)
(* it stands for, except logging in worker.go).                            *)
(*                                                                         *)
(* FixEnvPerGen is in the code since 083c83e: a worker names the database  *)
(* of a shard by its generation. WorkerShardBrokenSameWorkerEnv.cfg models *)
(* the code before that commit and still ends in NoInfraFromLoss.          *)
(*                                                                         *)
(* Actions and the Go functions they stand for:                            *)
(*   NextGen        runRemoteShard loop head + RunShard queueing           *)
(*                  (suite/remote.go, server/workerhub.go)                 *)
(*   ClaimTimeout   RunShard: ClaimWait fires, withdrawLocked under lock   *)
(*   Claim          WorkerHub.claim (one lock: dequeue, active, owner)     *)
(*   GetAnswer      worker claim answer read, runJob registers the key     *)
(*   AnswerLost     the claim answer never reaches the worker              *)
(*   OpenEnv        WorkerRunner.RunShard -> execution.openEnv (clone db)  *)
(*   Send           shipFile / httpOutput.send (report lines, then         *)
(*                  artifacts), runJob posting "done"                      *)
(*   Resp           the worker reads the answer to its call                *)
(*   NetErr         the worker's call fails (connection broken)            *)
(*   Stop           shard ctx cancelled: command killed, env closed,       *)
(*                  key removed from running                               *)
(*   Heartbeat      runner.heartbeats + WorkerHub.heartbeat/unknownTo      *)
(*   Silent/Back    the worker is not heard from / is heard again          *)
(*   Crash          the worker process dies (its shard db stays: the       *)
(*                  ledger sweep only drops databases older than a day)    *)
(*   Check          workerShardOut: assignmentOf (+ touch)                 *)
(*   Append         shardSink.Report (appendTo, refuses when closed)       *)
(*   ArtLock/Read/Fail  shardSink.Artifacts: takes the sink mutex, then    *)
(*                  reads the request body while holding it                *)
(*   Done           workerShardOut "done" -> WorkerHub.finish (CAS)        *)
(*   TickGone       RunShard ticker: !aliveLocked under the lock           *)
(*   SettleLost     RunShard: a.settle() after unlocking                   *)
(*   TakeDone       RunShard: <-a.done                                     *)
(*   CtxDone        RunShard: <-ctx.Done, a.settle()                       *)
(*   Remove         deferred WorkerHub.remove                              *)
(*   Close          runRemoteShard: sink.close(); stopTail; <-tailDone     *)
(*   Decide         runRemoteShard switch + ingest.abandon/forget/finish   *)
(*   TakeSlot       execution.takeSlot (the run's own slot pool)           *)
(*   LocalRun       runRequeued                                            *)
(*                                                                         *)
(* Bounds: see the .cfg files (2 workers, 1 shard, 1 test, 2 generations,  *)
(* worker capacity 2, one loss). The two slot configs: 2 shards, 1 worker, *)
(* no loss, 1 generation and SlotsHeld only; with 2 generations and the    *)
(* liveness property the search passed 7.7 million states and was stopped. *)
(* Fixed in 91a18b8: the artifact upload is unpacked outside the sink's  *)
(* mutex (FixUploadOutsideLock) and has a read deadline, so              *)
(* WorkerShardBrokenFrozenUpload.cfg describes the code before it.       *)
(* Not verified in the code: that a crashed worker's database stays (the   *)
(* Crash action assumes it).                                               *)
(*                                                                         *)
(* Left out: test failures (every test passes, so needsExit is always     *)
(* true), the log stream (same guards as the report), revocation (it       *)
(* settles like a heartbeat), server restart (runs are cancelled and run   *)
(* ids never repeat), the queue order (any queued shard may be claimed),   *)
(* real time (silence long enough is one step; the heartbeat grace is      *)
(* taken as long enough for a claim answer in flight), a heartbeat         *)
(* answer that arrives late, the machine gate, hooks and the run timeout   *)
(* (Cancel stands for it).                                                 *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS Workers, Shards, T, MaxTries, Cap, Slots, MaxLoss,
  ConnErrors,       \* TRUE: a silent peer's connections end in an error (TCP
                    \* keepalive); FALSE: the worker process is stopped and its
                    \* kernel keeps the connection open
  AllowCancel,
  \* guards of the code: TRUE is the code as it is
  CloseFirst,        \* sink closed and tail drained before deciding
  SettleCAS,         \* finish / settle decide the outcome once
  SlotGuard,         \* a requeued shard waits for a slot of the run
  RerunUnseenEnd,    \* all reported but end unseen: run them all again
  RequeueUnreported, \* tests a lost worker did not report run again
  \* fixes: FALSE is the code as it is
  FixEnvPerGen,         \* a generation never meets another one's database
  FixUploadOutsideLock  \* closing the sink does not wait for an upload

None == "none"
Tests == 1..T
End == T + 1
Gens == 1..MaxTries
Execs == Workers \X Shards \X Gens
NoReq == [kind |-> None, st |-> None, n |-> 0, orphan |-> FALSE]
Idle == [ph |-> None, k |-> 1, res |-> "ok"]

VARIABLES
  online, lossLeft,               \* worker reachable; losses left
  ws, env, rq,                    \* worker side: exec state, shard db, call
  pc, gen, queued, active, owner, settled, outcome, ret,  \* primary, per shard
  pending, jobT, sinkOpen, lock,
  rec, exitSeen, taken, used, verdict, cancelled

vars == <<online, lossLeft, ws, env, rq, pc, gen, queued, active, owner, settled,
          outcome, ret, pending, jobT, sinkOpen, lock, rec, exitSeen, taken, used,
          verdict, cancelled>>
primary == <<pc, gen, queued, active, owner, settled, outcome, ret, pending, jobT,
             sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

Init ==
  /\ online = [w \in Workers |-> TRUE]
  /\ lossLeft = MaxLoss
  /\ ws = [x \in Execs |-> Idle]
  /\ env = [x \in Execs |-> FALSE]
  /\ rq = [x \in Execs |-> NoReq]
  /\ pc = [s \in Shards |-> "next"]
  /\ gen = [s \in Shards |-> 0]
  /\ queued = [s \in Shards |-> FALSE]
  /\ active = [s \in Shards |-> FALSE]
  /\ owner = [s \in Shards |-> None]
  /\ settled = [x \in Shards \X Gens |-> FALSE]   \* assignment.settled, one per generation
  /\ outcome = [x \in Shards \X Gens |-> None]    \* what a.done holds
  /\ ret = [s \in Shards |-> None]
  /\ pending = [s \in Shards |-> Tests]
  /\ jobT = [x \in Shards \X Gens |-> {}]
  /\ sinkOpen = [x \in Shards \X Gens |-> FALSE]
  /\ lock = [x \in Shards \X Gens |-> FALSE]
  /\ rec = [s \in Shards |-> [t \in Tests |-> {}]]
  /\ exitSeen = [s \in Shards |-> FALSE]
  /\ taken = [s \in Shards |-> {}]
  /\ used = [s \in Shards |-> {}]
  /\ verdict = [s \in Shards |-> None]
  /\ cancelled = FALSE

Min(S) == CHOOSE m \in S : \A n \in S : m <= n
Held(w) == Cardinality({s \in Shards : active[s] /\ owner[s] = w})
Busy(w) == Cardinality({x \in Execs : x[1] = w /\ ws[x].ph # None})
Owns(w, s, g) == active[s] /\ owner[s] = w /\ gen[s] = g
\* the server answers a call; an orphaned call (the worker stopped waiting) just ends
Answer(x, st) == rq' = [rq EXCEPT ![x] = IF @.orphan THEN NoReq ELSE [@ EXCEPT !.st = st]]
\* the worker stops waiting for its call
Abandon(r) == IF r.kind = None THEN r ELSE IF r.st = "sent" THEN NoReq ELSE [r EXCEPT !.orphan = TRUE]

----------------------------------------------------------------------------
\* Primary: runRemoteShard and WorkerHub.RunShard

NextGen(s) ==   \* remote.go:136-149, workerhub.go:205-209
  /\ pc[s] = "next"
  /\ LET g == gen[s] + 1 IN
     /\ gen' = [gen EXCEPT ![s] = g]
     /\ jobT' = [jobT EXCEPT ![<<s, g>>] = pending[s]]
     /\ sinkOpen' = [sinkOpen EXCEPT ![<<s, g>>] = TRUE]
  /\ queued' = [queued EXCEPT ![s] = TRUE]
  /\ active' = [active EXCEPT ![s] = FALSE]
  /\ owner' = [owner EXCEPT ![s] = None]
  /\ ret' = [ret EXCEPT ![s] = None]
  /\ pc' = [pc EXCEPT ![s] = "wait"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, settled, outcome, pending, lock, rec, exitSeen, taken, used, verdict, cancelled>>

ClaimTimeout(s) ==   \* workerhub.go:216-222 (withdraw under the claim lock)
  /\ pc[s] = "wait" /\ queued[s]
  /\ queued' = [queued EXCEPT ![s] = FALSE]
  /\ ret' = [ret EXCEPT ![s] = "noworker"]
  /\ pc' = [pc EXCEPT ![s] = "remove"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, active, owner, settled, outcome, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

TickGone(s) ==   \* workerhub.go:233-236: decided under the lock
  /\ pc[s] = "wait" /\ active[s] /\ ~online[owner[s]]
  /\ pc' = [pc EXCEPT ![s] = "gone"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

SettleLost(s) ==   \* workerhub.go:237: acted on after the lock is gone
  /\ pc[s] = "gone"
  /\ IF ~settled[<<s, gen[s]>>] \/ ~SettleCAS
       THEN /\ settled' = [settled EXCEPT ![<<s, gen[s]>>] = TRUE]
            /\ ret' = [ret EXCEPT ![s] = "lost"]
            /\ pc' = [pc EXCEPT ![s] = "remove"]
       ELSE /\ pc' = [pc EXCEPT ![s] = "wait"]
            /\ UNCHANGED <<settled, ret>>
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, outcome, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

TakeDone(s) ==   \* workerhub.go:231-232
  /\ pc[s] \in {"wait", "gone"} /\ outcome[<<s, gen[s]>>] # None
  /\ ret' = [ret EXCEPT ![s] = outcome[<<s, gen[s]>>]]
  /\ used' = [used EXCEPT ![s] = IF outcome[<<s, gen[s]>>] \in {"ok", "err"} THEN @ \cup {gen[s]} ELSE @]
  /\ pc' = [pc EXCEPT ![s] = "remove"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, settled, outcome,
                 pending, jobT, sinkOpen, lock, rec, exitSeen, taken, verdict, cancelled>>

CtxDone(s) ==   \* workerhub.go:223-225, 240-242
  /\ cancelled /\ pc[s] \in {"wait", "gone"}
  /\ settled' = [settled EXCEPT ![<<s, gen[s]>>] = TRUE]
  /\ ret' = [ret EXCEPT ![s] = "cancelled"]
  /\ pc' = [pc EXCEPT ![s] = "remove"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, outcome, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

Remove(s) ==   \* workerhub.go:248-254 (deferred)
  /\ pc[s] = "remove"
  /\ queued' = [queued EXCEPT ![s] = FALSE]
  /\ active' = [active EXCEPT ![s] = FALSE]
  /\ pc' = [pc EXCEPT ![s] = "close"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, owner, settled, outcome, ret, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

Close(s) ==   \* remote.go:150-152, shardSink.close takes the sink mutex (remote.go:291)
  /\ pc[s] = "close"
  /\ IF CloseFirst
       THEN /\ (~lock[<<s, gen[s]>>] \/ FixUploadOutsideLock)
            /\ sinkOpen' = [sinkOpen EXCEPT ![<<s, gen[s]>>] = FALSE]
       ELSE UNCHANGED sinkOpen
  /\ pc' = [pc EXCEPT ![s] = "decide"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, lock, rec, exitSeen, taken, used, verdict, cancelled>>

Decide(s) ==   \* remote.go:153-181, ingest.finish, ingest.abandon, ingest.forget
  /\ pc[s] = "decide"
  /\ LET g == gen[s]
         left0 == {t \in pending[s] : g \notin rec[s][t]}
         rerunAll == left0 = {} /\ RerunUnseenEnd
         left == IF ~RequeueUnreported THEN {} ELSE IF rerunAll THEN pending[s] ELSE left0
     IN CASE ret[s] = "cancelled" ->
              /\ verdict' = [verdict EXCEPT ![s] = "cancelled"]
              /\ pc' = [pc EXCEPT ![s] = "verdict"]
              /\ UNCHANGED <<rec, exitSeen, pending>>
          [] ret[s] = "ok" ->   \* unreported tests end interrupted: a result of this gen
              /\ rec' = [rec EXCEPT ![s] = [t \in Tests |-> IF t \in left0 THEN @[t] \cup {g} ELSE @[t]]]
              /\ exitSeen' = [exitSeen EXCEPT ![s] = TRUE]
              /\ verdict' = [verdict EXCEPT ![s] = "ran"]
              /\ pc' = [pc EXCEPT ![s] = "verdict"]
              /\ UNCHANGED pending
          [] ret[s] = "err" ->   \* res.Error: the worker could not run the shard
              /\ verdict' = [verdict EXCEPT ![s] = "infra"]
              /\ pc' = [pc EXCEPT ![s] = "verdict"]
              /\ UNCHANGED <<rec, exitSeen, pending>>
          [] OTHER ->   \* lost or noworker
              /\ rec' = IF rerunAll /\ RequeueUnreported
                          THEN [rec EXCEPT ![s] = [t \in Tests |-> IF t \in pending[s] THEN @[t] \ {g} ELSE @[t]]]
                          ELSE rec
              /\ pending' = [pending EXCEPT ![s] = left]
              /\ IF left = {}
                   THEN /\ verdict' = [verdict EXCEPT ![s] = "ran"]
                        /\ pc' = [pc EXCEPT ![s] = "verdict"]
                   ELSE /\ pc' = [pc EXCEPT ![s] = IF ret[s] = "noworker" \/ g >= MaxTries THEN "needslot" ELSE "next"]
                        /\ UNCHANGED verdict
              /\ UNCHANGED exitSeen
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, settled, outcome, ret, jobT,
                 sinkOpen, lock, taken, used, cancelled>>

TakeSlot(s) ==   \* run.go:459-467
  /\ pc[s] = "needslot"
  /\ IF cancelled
       THEN /\ pc' = [pc EXCEPT ![s] = "verdict"]
            /\ verdict' = [verdict EXCEPT ![s] = "cancelled"]
       ELSE /\ ~SlotGuard \/ Cardinality({x \in Shards : pc[x] = "local"}) < Slots
            /\ pc' = [pc EXCEPT ![s] = "local"]
            /\ UNCHANGED verdict
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, lock, rec, exitSeen, taken, used, cancelled>>

LocalRun(s) ==   \* remote.go:195-217 runRequeued, slot given back at its end
  /\ pc[s] = "local"
  /\ rec' = [rec EXCEPT ![s] = [t \in Tests |-> IF t \in pending[s] THEN @[t] \cup {0} ELSE @[t]]]
  /\ exitSeen' = [exitSeen EXCEPT ![s] = TRUE]
  /\ verdict' = [verdict EXCEPT ![s] = "ran"]
  /\ pc' = [pc EXCEPT ![s] = "verdict"]
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, lock, taken, used, cancelled>>

Cancel ==   \* the run is cancelled or times out
  /\ AllowCancel /\ ~cancelled
  /\ cancelled' = TRUE
  /\ UNCHANGED <<online, lossLeft, ws, env, rq, pc, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, lock, rec, exitSeen, taken, used, verdict>>

----------------------------------------------------------------------------
\* Hub: what the worker listener does with a call

Claim(w, s) ==   \* workerhub.go:282-293 under one lock; worker.go slots channel
  /\ online[w] /\ queued[s] /\ pc[s] = "wait"
  /\ Busy(w) < Cap /\ Held(w) < Cap
  /\ queued' = [queued EXCEPT ![s] = FALSE]
  /\ active' = [active EXCEPT ![s] = TRUE]
  /\ owner' = [owner EXCEPT ![s] = w]
  /\ ws' = [ws EXCEPT ![<<w, s, gen[s]>>] = [Idle EXCEPT !.ph = "answer"]]
  /\ UNCHANGED <<online, lossLeft, env, rq, pc, gen, settled, outcome, ret, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

Check(w, s, g) ==   \* workerio.go:44-51 assignmentOf
  LET x == <<w, s, g>> IN
  /\ rq[x].st = "sent" /\ online[w]
  /\ IF Owns(w, s, g) THEN rq' = [rq EXCEPT ![x].st = "checked"] ELSE Answer(x, "no")
  /\ UNCHANGED <<online, lossLeft, ws, env, primary>>

Append(w, s, g) ==   \* workerio.go:54-62, shardSink.appendTo (remote.go:293-306)
  LET x == <<w, s, g>>  n == rq[x].n IN
  /\ rq[x].kind = "line" /\ rq[x].st = "checked"
  /\ IF sinkOpen[<<s, g>>]
       THEN /\ rec' = IF n <= T THEN [rec EXCEPT ![s][n] = @ \cup {g}] ELSE rec
            /\ Answer(x, "ok")
       ELSE /\ Answer(x, "no")
            /\ UNCHANGED rec
  /\ UNCHANGED <<online, lossLeft, ws, env, pc, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, lock, exitSeen, taken, used, verdict, cancelled>>

ArtLock(w, s, g) ==   \* shardSink.Artifacts: s.mu.Lock, closed check (remote.go:317-322)
  LET x == <<w, s, g>> IN
  /\ rq[x].kind = "art" /\ rq[x].st = "checked" /\ ~lock[<<s, g>>]
  /\ IF sinkOpen[<<s, g>>]
       THEN /\ lock' = [lock EXCEPT ![<<s, g>>] = TRUE]
            /\ rq' = [rq EXCEPT ![x].st = "lock"]
       ELSE /\ Answer(x, "no")
            /\ UNCHANGED lock
  /\ UNCHANGED <<online, lossLeft, ws, env, pc, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, rec, exitSeen, taken, used, verdict, cancelled>>

ArtRead(w, s, g) ==   \* UntarConfined reads the body to its end, mutex still held (remote.go:323)
  LET x == <<w, s, g>> IN
  /\ rq[x].st = "lock" /\ online[w] /\ ~rq[x].orphan
  /\ lock' = [lock EXCEPT ![<<s, g>>] = FALSE]
  /\ Answer(x, IF sinkOpen[<<s, g>>] THEN "ok" ELSE "no")
  /\ UNCHANGED <<online, lossLeft, ws, env, pc, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, rec, exitSeen, taken, used, verdict, cancelled>>

ArtFail(w, s, g) ==   \* the body read fails: the worker closed it, or keepalive gave up
  LET x == <<w, s, g>> IN
  /\ rq[x].st = "lock"
  /\ rq[x].orphan \/ (~online[w] /\ ConnErrors)
  /\ lock' = [lock EXCEPT ![<<s, g>>] = FALSE]
  /\ Answer(x, "no")
  /\ UNCHANGED <<online, lossLeft, ws, env, pc, gen, queued, active, owner, settled, outcome, ret,
                 pending, jobT, sinkOpen, rec, exitSeen, taken, used, verdict, cancelled>>

Done(w, s, g) ==   \* workerio.go:65-71 -> finish (workerhub.go:269-275)
  LET x == <<w, s, g>> IN
  /\ rq[x].kind = "done" /\ rq[x].st = "checked"
  /\ IF ~settled[<<s, g>>] \/ ~SettleCAS
       THEN /\ settled' = [settled EXCEPT ![<<s, g>>] = TRUE]
            /\ outcome' = [outcome EXCEPT ![<<s, g>>] = ws[x].res]
            /\ taken' = [taken EXCEPT ![s] = @ \cup {g}]
            /\ Answer(x, "ok")
       ELSE /\ Answer(x, "no")
            /\ UNCHANGED <<settled, outcome, taken>>
  /\ UNCHANGED <<online, lossLeft, ws, env, pc, gen, queued, active, owner, ret, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, used, verdict, cancelled>>

Heartbeat(w) ==   \* worker.go heartbeats; workerhub.go:114-130 heartbeat + unknownTo
  /\ online[w]
  /\ LET lostS == {s \in Shards : active[s] /\ owner[s] = w /\ ~settled[<<s, gen[s]>>]
                                  /\ ws[<<w, s, gen[s]>>].ph = None}
         drop == {x \in Execs : x[1] = w /\ ws[x].ph \in {"listed", "run"} /\ ~Owns(w, x[2], x[3])}
     IN /\ settled' = [x \in Shards \X Gens |-> settled[x] \/ (x[1] \in lostS /\ x[2] = gen[x[1]])]
        /\ outcome' = [x \in Shards \X Gens |-> IF x[1] \in lostS /\ x[2] = gen[x[1]] THEN "lost" ELSE outcome[x]]
        /\ ws' = [x \in Execs |-> IF x \in drop THEN [ws[x] EXCEPT !.ph = "stop"] ELSE ws[x]]
  /\ UNCHANGED <<online, lossLeft, env, rq, pc, gen, queued, active, owner, ret, pending, jobT,
                 sinkOpen, lock, rec, exitSeen, taken, used, verdict, cancelled>>

----------------------------------------------------------------------------
\* Worker

GetAnswer(w, s, g) ==   \* runner.claim answer read; runJob puts the key in running
  LET x == <<w, s, g>> IN
  /\ ws[x].ph = "answer" /\ online[w]
  /\ ws' = [ws EXCEPT ![x].ph = "listed"]
  /\ UNCHANGED <<online, lossLeft, env, rq, primary>>

AnswerLost(w, s, g) ==   \* the claim answer is lost; nothing runs
  LET x == <<w, s, g>> IN
  /\ ws[x].ph = "answer" /\ ~online[w]
  /\ ws' = [ws EXCEPT ![x] = Idle]
  /\ UNCHANGED <<online, lossLeft, env, rq, primary>>

OpenEnv(w, s, g) ==   \* remote_worker.go:133-139 openEnv -> Clone (env.go:57-62)
  LET x == <<w, s, g>>
      clash == ~FixEnvPerGen /\ \E g2 \in Gens \ {g} : env[<<w, s, g2>>]
  IN
  /\ ws[x].ph = "listed"
  /\ IF clash   \* createdb: the name (run, shard, no generation) exists
       THEN /\ ws' = [ws EXCEPT ![x].ph = "fail", ![x].res = "err"]
            /\ UNCHANGED env
       ELSE /\ ws' = [ws EXCEPT ![x].ph = "run"]
            /\ env' = [env EXCEPT ![x] = TRUE]
  /\ UNCHANGED <<online, lossLeft, rq, primary>>

Send(w, s, g) ==   \* shipFile report lines, then Artifacts, then the "done" post
  LET x == <<w, s, g>>  k == ws[x].k IN
  /\ online[w] /\ rq[x].kind = None
  /\ \/ /\ ws[x].ph = "run"
        /\ rq' = [rq EXCEPT ![x] =
                    IF k <= End
                      THEN [kind |-> "line", st |-> "sent", orphan |-> FALSE,
                            n |-> Min({m \in jobT[<<s, g>>] \cup {End} : m >= k})]
                      ELSE [kind |-> "art", st |-> "sent", n |-> 0, orphan |-> FALSE]]
     \/ /\ ws[x].ph \in {"fail", "closed"}
        /\ rq' = [rq EXCEPT ![x] = [kind |-> "done", st |-> "sent", n |-> 0, orphan |-> FALSE]]
  /\ UNCHANGED <<online, lossLeft, ws, env, primary>>

Resp(w, s, g) ==   \* httpOutput.send / runJob read the answer
  LET x == <<w, s, g>>  r == rq[x] IN
  /\ r.kind # None /\ r.st \in {"ok", "no"} /\ ~r.orphan /\ online[w]
  /\ CASE r.kind = "line" ->
            /\ ws' = [ws EXCEPT ![x] = IF r.st = "ok" THEN [@ EXCEPT !.k = r.n + 1] ELSE [@ EXCEPT !.ph = "stop"]]
            /\ UNCHANGED env
       [] r.kind = "art" ->   \* remote_worker.go:174-176: artifacts, then e.close
            /\ ws' = [ws EXCEPT ![x].ph = IF r.st = "ok" THEN "closed" ELSE "stop"]
            /\ env' = IF r.st = "ok" THEN [env EXCEPT ![x] = FALSE] ELSE env
       [] OTHER ->   \* done answered: runJob returns, the key leaves running
            /\ ws' = [ws EXCEPT ![x] = Idle]
            /\ UNCHANGED env
  /\ rq' = [rq EXCEPT ![x] = NoReq]
  /\ UNCHANGED <<online, lossLeft, primary>>

NetErr(w, s, g) ==   \* the call fails while the worker is cut off
  LET x == <<w, s, g>>  r == rq[x] IN
  /\ ConnErrors /\ ~online[w] /\ r.kind # None /\ ~r.orphan
  /\ ws' = [ws EXCEPT ![x] = IF r.kind = "done" THEN Idle ELSE [@ EXCEPT !.ph = "stop"]]
  /\ rq' = [rq EXCEPT ![x] = Abandon(r)]
  /\ UNCHANGED <<online, lossLeft, env, primary>>

Stop(w, s, g) ==   \* sctx cancelled: command killed, e.close (deferred), key deleted
  LET x == <<w, s, g>> IN
  /\ ws[x].ph = "stop"
  /\ ws' = [ws EXCEPT ![x] = Idle]
  /\ env' = [env EXCEPT ![x] = FALSE]
  /\ rq' = [rq EXCEPT ![x] = Abandon(@)]
  /\ UNCHANGED <<online, lossLeft, primary>>

Silent(w) ==
  /\ lossLeft > 0 /\ online[w]
  /\ online' = [online EXCEPT ![w] = FALSE]
  /\ lossLeft' = lossLeft - 1
  /\ UNCHANGED <<ws, env, rq, primary>>

Crash(w) ==   \* the process dies; its databases stay (Tracker.Sweep: only older than StaleAfter)
  /\ lossLeft > 0 /\ online[w]
  /\ online' = [online EXCEPT ![w] = FALSE]
  /\ lossLeft' = lossLeft - 1
  /\ ws' = [x \in Execs |-> IF x[1] = w THEN Idle ELSE ws[x]]
  /\ rq' = [x \in Execs |-> IF x[1] = w THEN Abandon(rq[x]) ELSE rq[x]]
  /\ UNCHANGED <<env, primary>>

Back(w) ==
  /\ ~online[w]
  /\ online' = [online EXCEPT ![w] = TRUE]
  /\ UNCHANGED <<lossLeft, ws, env, rq, primary>>

----------------------------------------------------------------------------

ShardStep(s) == NextGen(s) \/ ClaimTimeout(s) \/ TickGone(s) \/ SettleLost(s) \/ TakeDone(s)
                \/ CtxDone(s) \/ Remove(s) \/ Close(s) \/ Decide(s) \/ TakeSlot(s) \/ LocalRun(s)
ExecStep(w, s, g) == Check(w, s, g) \/ Append(w, s, g) \/ ArtLock(w, s, g) \/ ArtRead(w, s, g)
                \/ ArtFail(w, s, g) \/ Done(w, s, g) \/ GetAnswer(w, s, g) \/ OpenEnv(w, s, g)
                \/ Send(w, s, g) \/ Resp(w, s, g) \/ Stop(w, s, g)

Next ==
  \/ \E s \in Shards : ShardStep(s)
  \/ \E w \in Workers, s \in Shards : Claim(w, s)
  \/ \E w \in Workers, s \in Shards, g \in Gens : ExecStep(w, s, g) \/ AnswerLost(w, s, g) \/ NetErr(w, s, g)
  \/ \E w \in Workers : Heartbeat(w) \/ Silent(w) \/ Crash(w) \/ Back(w)
  \/ Cancel

\* Losses, crashes, returns, lost answers, broken calls and cancel are not fair: they may never happen.
\* Each action is fair on its own: Go's select picks among ready cases at random.
Fairness ==
  /\ \A s \in Shards :
       /\ WF_vars(NextGen(s)) /\ WF_vars(ClaimTimeout(s)) /\ WF_vars(TickGone(s))
       /\ WF_vars(SettleLost(s)) /\ WF_vars(TakeDone(s)) /\ WF_vars(CtxDone(s))
       /\ WF_vars(Remove(s)) /\ WF_vars(Close(s)) /\ WF_vars(Decide(s))
       /\ WF_vars(TakeSlot(s)) /\ WF_vars(LocalRun(s))
  /\ \A w \in Workers, s \in Shards : WF_vars(Claim(w, s))
  /\ \A w \in Workers, s \in Shards, g \in Gens :
       /\ WF_vars(Check(w, s, g)) /\ WF_vars(Append(w, s, g)) /\ WF_vars(ArtLock(w, s, g))
       /\ WF_vars(ArtRead(w, s, g)) /\ WF_vars(ArtFail(w, s, g)) /\ WF_vars(Done(w, s, g))
       /\ WF_vars(GetAnswer(w, s, g)) /\ WF_vars(OpenEnv(w, s, g)) /\ WF_vars(Send(w, s, g))
       /\ WF_vars(Resp(w, s, g)) /\ WF_vars(Stop(w, s, g))
  /\ \A w \in Workers : WF_vars(Heartbeat(w))

Spec == Init /\ [][Next]_vars /\ Fairness

----------------------------------------------------------------------------
\* Promises

\* A test's result is counted from one execution only (remote.go:113-115, 283-284).
CountedOnce == \A s \in Shards, t \in Tests : Cardinality(rec[s][t]) <= 1

\* A shard that ends with a verdict of results has one for every test: a lost worker's
\* tests run again (remote.go:113-115, docs/workers.md).
Complete == \A s \in Shards : verdict[s] = "ran" => \A t \in Tests : rec[s][t] # {}

\* Results are not taken from a command nobody saw end when it reported everything
\* (remote.go:115-116, 230-241).
ExitKnown == \A s \in Shards : verdict[s] = "ran" => exitSeen[s]

\* An end the worker was told was taken is the one the shard used (workerio.go:67);
\* a late end of a worker that was given up changes nothing. Cancel excepted.
EndAnsweredIsUsed ==
  \A s \in Shards : \A g \in taken[s] :
    g \in used[s] \/ cancelled \/ (g = gen[s] /\ pc[s] \in {"wait", "gone"})

\* A shard back from workers runs within the run's own slots (run.go:453-467).
SlotsHeld == Cardinality({s \in Shards : pc[s] = "local"}) <= Slots

\* Losing a worker does not end the run as an infrastructure failure (remote.go:113-115).
NoInfraFromLoss == \A s \in Shards : verdict[s] # "infra"

\* Every shard ends in a verdict, the run still finishes (docs/workers.md).
EveryShardEnds == <>(\A s \in Shards : pc[s] = "verdict")
=============================================================================
