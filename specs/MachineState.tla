---------------------------- MODULE MachineState ----------------------------
(***************************************************************************)
(* Several processes on one machine share one capacity through files in    *)
(* one directory:                                                          *)
(*   machine.lock  the guard (advisory file lock), held to read, check     *)
(*                 and write                                               *)
(*   t-<n>         a place in the line, locked by its owner                *)
(*   r-<id>        a reservation, locked by its owner                      *)
(* A file whose lock can be taken has a dead owner and is removed.  The    *)
(* lowest live ticket goes first.  A process started inside a reservation  *)
(* carries its id and takes nothing new.                                   *)
(*                                                                         *)
(* What each action stands for, the bounds, what is left out and when it   *)
(* was last compared with the code: README.md.                             *)
(*                                                                         *)
(* A hold of the guard is ONE step: nobody else reads the directory while  *)
(* it is held, and a process that dies inside it leaves only files whose   *)
(* locks are free.  The switch NoGuard takes that away.                    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
  Tops,      \* processes that ask for capacity on their own
  Kid,       \* the process started inside a reservation
  Parent,    \* the member of Tops that starts Kid
  Big,       \* the member of Tops that asks for 2 units (the others ask for 1)
  Capacity,
  Rounds,    \* requests each member of Tops makes; 0 = no limit
  MaxCrash, MaxFail, MaxCorrupt

CONSTANTS  \* switches that remove one protection; all FALSE in the good config
  NoGuard,             \* P1: check and write are two steps
  IgnoreTickets,       \* P2: the line is not consulted
  LockOutsideGuard,    \* P3: a ticket is visible, outside the guard, before it is locked
  Backfill,            \* P4: any waiter may go when it fits and the head does not
  IgnoreCorrupt,       \* P5: a corrupt entry counts as nothing
  DeleteLockedCorrupt, \* P5: a corrupt entry is removed although it is locked
  NoNesting,           \* P6: the nested process waits in line like any other
  AcceptDeadId,        \* P6: a dead id in the variable is accepted
  IgnoreWriteFail      \* P7: a failed write of the reservation is ignored

CONSTANTS  \* choices the design leaves open; all FALSE in the good config
  NumberOutsideGuard,  \* a ticket number is read first and its file created later
  TicketRemovedLater,  \* the ticket is removed after the guard is let go
  ReusedIds,           \* a reservation id is the lowest free number
  UnlockBeforeUnlink,  \* release closes the lock, then unlinks the path
  RemoveOutsideGuard,  \* a dead reservation is judged, then unlinked, without the guard
  RewriteByRename,     \* the owner replaces its file and locks the new one afterwards
  CorruptCountsAsOne   \* a corrupt entry counts as 1 unit, not as the whole machine

Procs == Tops \cup {Kid}
Cost(p) == IF p = Big THEN 2 ELSE 1

VARIABLES
  pc,       \* where each process is
  tk,       \* the ticket file of each process
  rs,       \* the reservation file of each process
  kidId,    \* the id Kid was started with
  aim,      \* an id a process has decided to unlink and has not yet
  left,     \* requests left (when Rounds > 0)
  crashes, fails, corrupts

vars == <<pc, tk, rs, kidId, aim, left, crashes, fails, corrupts>>

NoTk == [vis |-> FALSE, held |-> FALSE, num |-> 0]
NoRs == [vis |-> FALSE, held |-> FALSE, bad |-> FALSE, id |-> 0]

\* vis: the path exists; held: its owner holds the lock; bad: unreadable content

Init ==
  /\ pc = [p \in Procs |-> IF p = Kid THEN "off" ELSE "idle"]
  /\ tk = [p \in Procs |-> NoTk]
  /\ rs = [p \in Procs |-> NoRs]
  /\ kidId = 0
  /\ aim = [p \in Procs |-> 0]
  /\ left = [p \in Procs |-> Rounds]
  /\ crashes = 0 /\ fails = 0 /\ corrupts = 0

-----------------------------------------------------------------------------
(* Ticket numbers.  Only their order matters, so after a removal they are  *)
(* renumbered 1..n, which keeps the state space finite while requests go   *)
(* on for ever.  Not when a number can be held outside the guard.          *)

Renumber == ~(NoGuard \/ NumberOutsideGuard \/ LockOutsideGuard)

Compact(t) ==
  IF Renumber
  THEN [p \in Procs |->
          IF t[p].vis
          THEN [t[p] EXCEPT !.num =
                  Cardinality({q \in Procs : t[q].vis /\ t[q].num <= t[p].num})]
          ELSE NoTk]
  ELSE t

Numbers == {0} \cup {tk[q].num : q \in {r \in Procs : tk[r].vis}}
NextNum == 1 + (CHOOSE n \in Numbers : \A m \in Numbers : m <= n)
Taken(n) == \E q \in Procs : tk[q].vis /\ tk[q].num = n

(* Reservation ids. *)
IdxOf == CHOOSE f \in [Procs -> 1..Cardinality(Procs)] :
           \A p, q \in Procs : f[p] = f[q] => p = q
IdInUse(n) == \E q \in Procs : rs[q].vis /\ rs[q].id = n
NewId(p) ==
  IF ReusedIds
  THEN CHOOSE n \in 1..Cardinality(Procs) :
         ~IdInUse(n) /\ \A m \in 1..(n - 1) : IdInUse(m)
  ELSE IdxOf[p]

-----------------------------------------------------------------------------
(* What a reader of the directory concludes. *)

Sum[S \in SUBSET Procs] ==
  IF S = {} THEN 0
  ELSE LET p == CHOOSE x \in S : TRUE IN Cost(p) + Sum[S \ {p}]

Weight(q) ==
  IF ~rs[q].vis THEN 0
  ELSE IF ~rs[q].bad THEN Cost(q)
  ELSE IF IgnoreCorrupt THEN 0
  ELSE IF CorruptCountsAsOne THEN 1
  ELSE Capacity

Counted[S \in SUBSET Procs] ==
  IF S = {} THEN 0
  ELSE LET p == CHOOSE x \in S : TRUE IN Weight(p) + Counted[S \ {p}]

Fits(p) == Counted[Procs] + Cost(p) <= Capacity

IsHead(p) == \A q \in Procs \ {p} : tk[q].vis => tk[q].num > tk[p].num

Eligible(p) ==
  /\ Fits(p)
  /\ \/ IgnoreTickets
     \/ IsHead(p)
     \/ Backfill /\ \E q \in Procs : tk[q].vis /\ IsHead(q) /\ ~Fits(q)

-----------------------------------------------------------------------------
(* TakeTicket: join the line.  With the guard: number, create and lock in  *)
(* one hold.                                                               *)

Wants(p) ==
  \/ p \in Tops /\ pc[p] = "idle" /\ (Rounds = 0 \/ left[p] > 0)
  \/ p = Kid /\ NoNesting /\ pc[p] = "spawned"

Retry(p) == IF p = Kid THEN "spawned" ELSE "idle"

TakeTicket(p) ==
  /\ Wants(p)
  /\ IF NoGuard \/ NumberOutsideGuard
     THEN /\ tk' = [tk EXCEPT ![p] = [vis |-> FALSE, held |-> FALSE, num |-> NextNum]]
          /\ pc' = [pc EXCEPT ![p] = "naming"]
     ELSE IF LockOutsideGuard
     THEN /\ tk' = [tk EXCEPT ![p] = [vis |-> TRUE, held |-> FALSE, num |-> NextNum]]
          /\ pc' = [pc EXCEPT ![p] = "ticketing"]
     ELSE /\ tk' = [tk EXCEPT ![p] = [vis |-> TRUE, held |-> TRUE, num |-> NextNum]]
          /\ pc' = [pc EXCEPT ![p] = "waiting"]
  /\ UNCHANGED <<rs, kidId, aim, left, crashes, fails, corrupts>>

\* TakeTicket, second step when the number was read outside the guard: the
\* file is created already locked, and creating a name that exists fails.
CreateTicket(p) ==
  /\ pc[p] = "naming"
  /\ IF Taken(tk[p].num)
     THEN /\ tk' = [tk EXCEPT ![p] = NoTk]
          /\ pc' = [pc EXCEPT ![p] = Retry(p)]
     ELSE /\ tk' = [tk EXCEPT ![p] = [vis |-> TRUE, held |-> TRUE, num |-> @.num]]
          /\ pc' = [pc EXCEPT ![p] = "waiting"]
  /\ UNCHANGED <<rs, kidId, aim, left, crashes, fails, corrupts>>

\* TakeTicket, second step under LockOutsideGuard.  If the file was removed
\* meanwhile, the lock lands on an unlinked file and the path stays gone.
LockTicket(p) ==
  /\ pc[p] = "ticketing"
  /\ tk' = [tk EXCEPT ![p].held = tk[p].vis]
  /\ pc' = [pc EXCEPT ![p] = "waiting"]
  /\ UNCHANGED <<rs, kidId, aim, left, crashes, fails, corrupts>>

-----------------------------------------------------------------------------
(* Writing the reservation. *)

Reserve(p) ==
  /\ rs' = [rs EXCEPT ![p] =
              [vis |-> TRUE, held |-> TRUE, bad |-> FALSE, id |-> NewId(p)]]
  /\ IF TicketRemovedLater
     THEN /\ pc' = [pc EXCEPT ![p] = "dropping"]
          /\ UNCHANGED tk
     ELSE /\ pc' = [pc EXCEPT ![p] = "running"]
          /\ tk' = Compact([tk EXCEPT ![p] = NoTk])
  /\ UNCHANGED <<kidId, aim, left, crashes, fails, corrupts>>

\* The write fails (full disk, read-only directory).  It may leave nothing,
\* or a partial file that nobody holds.
WriteFails(p) ==
  /\ fails < MaxFail
  /\ fails' = fails + 1
  /\ tk' = Compact([tk EXCEPT ![p] = NoTk])
  /\ IF IgnoreWriteFail
     THEN /\ pc' = [pc EXCEPT ![p] = "running"]
          /\ UNCHANGED rs
     ELSE /\ pc' = [pc EXCEPT ![p] = "refused"]
          /\ \/ UNCHANGED rs
             \/ rs' = [rs EXCEPT ![p] =
                  [vis |-> TRUE, held |-> FALSE, bad |-> TRUE, id |-> NewId(p)]]
  /\ UNCHANGED <<kidId, aim, left, crashes, corrupts>>

\* CheckAndWrite: under one hold of the guard, head of the line and fits,
\* then write.  A check that says no changes nothing and is not a step.
CheckAndWrite(p) ==
  /\ ~NoGuard
  /\ pc[p] = "waiting"
  /\ aim[p] = 0
  /\ Eligible(p)
  /\ Reserve(p) \/ WriteFails(p)

\* Look, then Write: the same two things without the guard.
Look(p) ==
  /\ NoGuard
  /\ pc[p] = "waiting"
  /\ Eligible(p)
  /\ pc' = [pc EXCEPT ![p] = "looked"]
  /\ UNCHANGED <<tk, rs, kidId, aim, left, crashes, fails, corrupts>>

Write(p) ==
  /\ pc[p] = "looked"
  /\ Reserve(p) \/ WriteFails(p)

DropTicket(p) ==
  /\ pc[p] = "dropping"
  /\ tk' = Compact([tk EXCEPT ![p] = NoTk])
  /\ pc' = [pc EXCEPT ![p] = "running"]
  /\ UNCHANGED <<rs, kidId, aim, left, crashes, fails, corrupts>>

-----------------------------------------------------------------------------
(* Release.  The parent releases only after the command it ran has ended. *)

Finish(p) ==
  /\ pc' = [pc EXCEPT ![p] = IF p = Kid THEN "done" ELSE "idle",
                      ![Kid] = IF p = Parent /\ @ \in {"done", "refused"}
                               THEN "off" ELSE @]
  /\ kidId' = IF p = Parent THEN 0 ELSE kidId
  /\ left' = IF Rounds > 0 /\ p \in Tops THEN [left EXCEPT ![p] = @ - 1] ELSE left

Release(p) ==
  /\ pc[p] = "running"
  /\ p = Parent => pc[Kid] \in {"off", "done", "refused", "dead"}
  /\ IF UnlockBeforeUnlink
     THEN /\ rs' = [rs EXCEPT ![p].held = FALSE]
          /\ aim' = [aim EXCEPT ![p] = rs[p].id]
          /\ pc' = [pc EXCEPT ![p] = "releasing"]
          /\ UNCHANGED <<kidId, left>>
     ELSE /\ rs' = [rs EXCEPT ![p] = NoRs]
          /\ Finish(p)
          /\ UNCHANGED aim
  /\ UNCHANGED <<tk, crashes, fails, corrupts>>

\* Release, second step under UnlockBeforeUnlink: unlink by NAME.
Unlink(p) ==
  /\ pc[p] = "releasing"
  /\ rs' = [q \in Procs |->
              IF q = p \/ (rs[q].vis /\ rs[q].id = aim[p]) THEN NoRs ELSE rs[q]]
  /\ aim' = [aim EXCEPT ![p] = 0]
  /\ Finish(p)
  /\ UNCHANGED <<tk, crashes, fails, corrupts>>

-----------------------------------------------------------------------------
(* RemoveDead: a waiter that reads the directory removes every entry of q  *)
(* whose lock it can take.                                                 *)

DeadTk(q) == tk[q].vis /\ ~tk[q].held
DeadRs(q) == rs[q].vis /\ (~rs[q].held \/ (DeleteLockedCorrupt /\ rs[q].bad))

RemoveDead(q) ==
  /\ \E w \in Procs \ {q} : pc[w] \in {"waiting", "looked"}
  /\ DeadTk(q) \/ (DeadRs(q) /\ ~RemoveOutsideGuard)
  /\ tk' = IF DeadTk(q) THEN Compact([tk EXCEPT ![q] = NoTk]) ELSE tk
  /\ rs' = IF DeadRs(q) /\ ~RemoveOutsideGuard
           THEN [rs EXCEPT ![q] = NoRs] ELSE rs
  /\ UNCHANGED <<pc, kidId, aim, left, crashes, fails, corrupts>>

\* RemoveDead in two steps without the guard (reservations only).
Judge(w) ==
  /\ RemoveOutsideGuard
  /\ pc[w] = "waiting"
  /\ aim[w] = 0
  /\ \E q \in Procs \ {w} :
       DeadRs(q) /\ aim' = [aim EXCEPT ![w] = rs[q].id]
  /\ UNCHANGED <<pc, tk, rs, kidId, left, crashes, fails, corrupts>>

Strike(w) ==
  /\ RemoveOutsideGuard
  /\ pc[w] = "waiting"
  /\ aim[w] # 0
  /\ rs' = [q \in Procs |->
              IF rs[q].vis /\ rs[q].id = aim[w] THEN NoRs ELSE rs[q]]
  /\ aim' = [aim EXCEPT ![w] = 0]
  /\ UNCHANGED <<pc, tk, kidId, left, crashes, fails, corrupts>>

-----------------------------------------------------------------------------
(* The owner rewrites its own file while it runs (what it observed).  In   *)
(* the good config the rewrite never leaves the path unlocked, so it is    *)
(* not a step.                                                             *)

Rewrite(p) ==
  /\ RewriteByRename
  /\ pc[p] = "running"
  /\ rs[p].vis
  /\ rs' = [rs EXCEPT ![p].held = FALSE, ![p].bad = FALSE]
  /\ pc' = [pc EXCEPT ![p] = "rewriting"]
  /\ UNCHANGED <<tk, kidId, aim, left, crashes, fails, corrupts>>

Relock(p) ==
  /\ pc[p] = "rewriting"
  /\ rs' = [rs EXCEPT ![p].held = rs[p].vis]
  /\ pc' = [pc EXCEPT ![p] = "running"]
  /\ UNCHANGED <<tk, kidId, aim, left, crashes, fails, corrupts>>

-----------------------------------------------------------------------------
(* Nesting.  The command of a running parent starts Kid with the parent's  *)
(* id in a variable.                                                       *)

Spawn ==
  /\ pc[Parent] = "running"
  /\ pc[Kid] = "off"
  /\ pc' = [pc EXCEPT ![Kid] = "spawned"]
  /\ kidId' = rs[Parent].id
  /\ UNCHANGED <<tk, rs, aim, left, crashes, fails, corrupts>>

\* NestedEnter: the id is alive if a file of that name exists and is locked.
NestedEnter ==
  /\ ~NoNesting
  /\ pc[Kid] = "spawned"
  /\ pc' = [pc EXCEPT ![Kid] =
       IF AcceptDeadId \/ \E q \in Procs : rs[q].vis /\ rs[q].held /\ rs[q].id = kidId
       THEN "inside" ELSE "refused"]
  /\ UNCHANGED <<tk, rs, kidId, aim, left, crashes, fails, corrupts>>

NestedExit ==
  /\ pc[Kid] = "inside"
  /\ pc' = [pc EXCEPT ![Kid] = "done"]
  /\ UNCHANGED <<tk, rs, kidId, aim, left, crashes, fails, corrupts>>

-----------------------------------------------------------------------------
(* Failures. *)

\* Crash: the process dies at any step; the OS drops its locks, its files
\* stay.  A killed parent does not kill Kid.
Crash(p) ==
  /\ crashes < MaxCrash
  /\ pc[p] \in {"naming", "ticketing", "waiting", "looked", "dropping",
                "running", "rewriting", "releasing", "spawned", "inside"}
  /\ crashes' = crashes + 1
  /\ pc' = [pc EXCEPT ![p] = "dead"]
  /\ tk' = [tk EXCEPT ![p] = IF @.vis THEN [@ EXCEPT !.held = FALSE] ELSE NoTk]
  /\ rs' = [rs EXCEPT ![p] = IF @.vis THEN [@ EXCEPT !.held = FALSE] ELSE NoRs]
  /\ aim' = [aim EXCEPT ![p] = 0]
  /\ UNCHANGED <<kidId, left, fails, corrupts>>

\* The content of a live reservation becomes unreadable.
Corrupt(p) ==
  /\ corrupts < MaxCorrupt
  /\ rs[p].vis /\ rs[p].held /\ ~rs[p].bad
  /\ corrupts' = corrupts + 1
  /\ rs' = [rs EXCEPT ![p].bad = TRUE]
  /\ UNCHANGED <<pc, tk, kidId, aim, left, crashes, fails>>

-----------------------------------------------------------------------------
Next ==
  \/ \E p \in Procs :
       \/ TakeTicket(p) \/ CreateTicket(p) \/ LockTicket(p)
       \/ CheckAndWrite(p) \/ Look(p) \/ Write(p) \/ DropTicket(p)
       \/ Release(p) \/ Unlink(p)
       \/ RemoveDead(p) \/ Judge(p) \/ Strike(p)
       \/ Rewrite(p) \/ Relock(p)
       \/ Crash(p) \/ Corrupt(p)
  \/ Spawn \/ NestedEnter \/ NestedExit

\* Weak fairness on the steps a live process takes by itself.  None on
\* starting a request, spawning, rewriting, crashing or corrupting.
Fairness ==
  /\ \A p \in Procs :
       /\ WF_vars(CreateTicket(p)) /\ WF_vars(LockTicket(p))
       /\ WF_vars(CheckAndWrite(p)) /\ WF_vars(Look(p)) /\ WF_vars(Write(p))
       /\ WF_vars(DropTicket(p)) /\ WF_vars(Release(p)) /\ WF_vars(Unlink(p))
       /\ WF_vars(RemoveDead(p)) /\ WF_vars(Judge(p)) /\ WF_vars(Strike(p))
       /\ WF_vars(Relock(p))
  /\ WF_vars(TakeTicket(Kid))
  /\ WF_vars(NestedEnter) /\ WF_vars(NestedExit)

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* Promises. *)

Holding == {"running", "dropping", "rewriting"}
Waiting == {"waiting", "looked"}
Held == Sum[{p \in Procs : pc[p] \in Holding}]

TypeOK ==
  /\ pc \in [Procs -> {"idle", "off", "naming", "ticketing", "waiting",
                       "looked", "dropping", "running", "rewriting",
                       "releasing", "spawned", "inside", "done", "refused",
                       "dead"}]
  /\ \A p \in Procs : tk[p].num \in Nat /\ rs[p].id \in Nat

\* P1  The sum of live reservations never exceeds the capacity.
SumFits == Held <= Capacity

Starts(p) == pc[p] \in Waiting /\ pc'[p] \in {"running", "dropping"}

\* P2  Every waiting request is admitted some day (all of them fit the
\*     empty machine), unless it dies or is refused.
AllAdmitted ==
  \A p \in Tops :
    (pc[p] = "waiting") ~> (pc[p] \in {"running", "dropping", "dead", "refused"})

\* P3  Nothing a live process relies on is removed by someone else...
Relies == {"ticketing", "waiting", "looked", "dropping", "running", "rewriting"}
NothingLiveFreed ==
  [][\A q \in Procs :
       (pc[q] \in Relies /\ pc'[q] = pc[q]) =>
         /\ (tk[q].vis => tk'[q].vis)
         /\ (rs[q].vis => rs'[q].vis)]_vars

\*     ... and what a dead one left is removed while anybody waits.
HasEntry(q) == tk[q].vis \/ rs[q].vis
DeadFreed ==
  \A q \in Procs :
    (pc[q] = "dead" /\ HasEntry(q))
      ~> (~HasEntry(q) \/ \A w \in Procs : pc[w] # "waiting")

\* P4  The lowest live ticket goes first; a big request is not starved.
LowestFirst ==
  [][\A p \in Procs : Starts(p) =>
       \A q \in Procs \ {p} :
         ~(pc[q] \in Waiting /\ tk[q].vis /\ tk[q].num < tk[p].num)]_vars
BigNotStarved ==
  (pc[Big] = "waiting") ~> (pc[Big] \in {"running", "dropping", "dead", "refused"})

\* P5  A corrupt live entry still counts: nothing starts that would take the
\*     real total over the capacity...
CorruptCounts ==
  [][\A p \in Procs :
       (Starts(p) /\ \E q \in Procs : pc[q] \in Holding /\ rs[q].vis /\ rs[q].bad)
         => Held + Cost(p) <= Capacity]_vars

\*     ... and it is not removed while it is locked.
CorruptKept ==
  [][\A q \in Procs :
       (rs[q].vis /\ rs[q].bad /\ rs[q].held /\ pc'[q] = pc[q]) => rs'[q].vis]_vars

\* P6  A nested process never waits for ever...
NestedProgress ==
  (pc[Kid] \in {"spawned", "waiting"})
    ~> (pc[Kid] \in {"inside", "running", "done", "refused", "dead", "off"})

\*     ... and it enters only while the reservation it was started in is live.
DeadIdRefused ==
  [][(pc[Kid] = "spawned" /\ pc'[Kid] = "inside") =>
       /\ pc[Parent] \in Holding
       /\ rs[Parent].vis /\ rs[Parent].held /\ rs[Parent].id = kidId]_vars

\* P7  Nothing starts without a reservation of its own.  (A nested process
\*     starts inside its parent's: see DeadIdRefused.)
StartsReserved ==
  [][\A p \in Procs : Starts(p) => rs'[p].vis /\ rs'[p].held]_vars
=============================================================================
