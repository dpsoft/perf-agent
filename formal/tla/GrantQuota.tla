------------------------------ MODULE GrantQuota ------------------------------
(* Model of the --gpu-max-workers grant protocol.

   Workers ask the agent for permission before loading CUPTI. The agent keeps
   a ledger of charged lifetimes. Replies can be lost when the worker times
   out, workers die at any time, and the agent can restart and lose its
   ledger. The safety property is that no more than N workers ever hold, or
   are about to act on, a grant: a worker that received 'G' counts from the
   moment it can act on it, before it has mapped libcupti.

   Each worker is one lifetime; PID reuse is a different worker. *)
EXTENDS Naturals, FiniteSets

CONSTANTS Workers, N

VARIABLES
    wstate,     \* worker: "unborn" | "asking" | "gotG" | "active" | "dormant" | "dead"
    conn,       \* worker -> "none" | "open" | "closed"   (the grant socket)
    buf,        \* worker -> "none" | "G" | "D"           (reply written, not yet read)
    agentUp,    \* the agent is running and serving
    barrier,    \* TRUE while a fresh agent has not finished bootstrap accounting
    charged,    \* set of workers holding a slot
    candidates, \* set of workers the agent knows asked (or found at bootstrap)
    unknown,    \* charged at bootstrap: possible earlier permission
    decided,    \* worker -> "none" | "G" | "D"   cached decision
    mayDelivered \* set of workers whose 'G' may have reached them

vars == <<wstate, conn, buf, agentUp, barrier, charged, candidates, unknown, decided, mayDelivered>>

Live(w)     == wstate[w] \notin {"unborn", "dead"}
MapsShim(w) == wstate[w] \in {"asking", "gotG", "active", "dormant"}
Initialized == {w \in Workers : wstate[w] \in {"gotG", "active"}}

Init ==
    /\ wstate = [w \in Workers |-> "unborn"]
    /\ conn = [w \in Workers |-> "none"]
    /\ buf = [w \in Workers |-> "none"]
    /\ agentUp = TRUE
    /\ barrier = FALSE
    /\ charged = {}
    /\ candidates = {}
    /\ unknown = {}
    /\ decided = [w \in Workers |-> "none"]
    /\ mayDelivered = {}

\* A worker reaches cuInit and connects. With no agent it finds no listener.
Ask(w) ==
    /\ wstate[w] = "unborn"
    /\ IF agentUp
         THEN /\ wstate' = [wstate EXCEPT ![w] = "asking"]
              /\ conn' = [conn EXCEPT ![w] = "open"]
         ELSE /\ wstate' = [wstate EXCEPT ![w] = "dormant"]
              /\ UNCHANGED conn
    /\ UNCHANGED <<buf, agentUp, barrier, charged, candidates, unknown, decided, mayDelivered>>

\* Capacity: a new lifetime needs charged < N; an unknown one excludes its own charge.
CanGrant(w) ==
    IF w \in unknown THEN Cardinality(charged \ {w}) < N ELSE Cardinality(charged) < N

\* The agent serves a request whose connection it accepted. One write attempt.
Serve(w) ==
    /\ agentUp /\ ~barrier
    /\ wstate[w] \in {"asking", "dormant"} /\ conn[w] \in {"open", "closed"}
    /\ decided[w] = "none"
    /\ LET g == CanGrant(w) IN
       /\ decided' = [decided EXCEPT ![w] = IF g THEN "G" ELSE "D"]
       /\ candidates' = candidates \cup {w}
       /\ IF g
            THEN IF conn[w] = "open"
                   THEN \* the byte is accepted: it may be read
                        /\ charged' = charged \cup {w}
                        /\ mayDelivered' = mayDelivered \cup {w}
                        /\ buf' = [buf EXCEPT ![w] = "G"]
                   ELSE \* first attempt failed with zero bytes: roll back,
                        \* unless an earlier charge (unknown) exists
                        /\ charged' = IF w \in unknown THEN charged ELSE charged
                        /\ UNCHANGED <<mayDelivered, buf>>
            ELSE /\ IF conn[w] = "open" THEN buf' = [buf EXCEPT ![w] = "D"] ELSE UNCHANGED buf
                 /\ UNCHANGED <<charged, mayDelivered>>
    /\ conn' = [conn EXCEPT ![w] = "none"]
    /\ UNCHANGED <<wstate, agentUp, barrier, unknown>>

\* The worker reads its reply.
Read(w) ==
    /\ wstate[w] = "asking" /\ buf[w] # "none"
    /\ wstate' = [wstate EXCEPT ![w] = IF buf[w] = "G" THEN "gotG" ELSE "dormant"]
    /\ buf' = [buf EXCEPT ![w] = "none"]
    /\ UNCHANGED <<conn, agentUp, barrier, charged, candidates, unknown, decided, mayDelivered>>

\* The worker's deadline expires: it closes and stays dormant for life,
\* whether or not a reply is sitting unread.
Timeout(w) ==
    /\ wstate[w] = "asking"
    /\ wstate' = [wstate EXCEPT ![w] = "dormant"]
    /\ conn' = [conn EXCEPT ![w] = IF conn[w] = "open" THEN "closed" ELSE conn[w]]
    /\ buf' = [buf EXCEPT ![w] = "none"]
    /\ UNCHANGED <<agentUp, barrier, charged, candidates, unknown, decided, mayDelivered>>

\* G received: dlopen libcupti.
Load(w) ==
    /\ wstate[w] = "gotG"
    /\ wstate' = [wstate EXCEPT ![w] = "active"]
    /\ UNCHANGED <<conn, buf, agentUp, barrier, charged, candidates, unknown, decided, mayDelivered>>

Die(w) ==
    /\ Live(w)
    /\ wstate' = [wstate EXCEPT ![w] = "dead"]
    /\ conn' = [conn EXCEPT ![w] = IF conn[w] = "open" THEN "closed" ELSE conn[w]]
    /\ buf' = [buf EXCEPT ![w] = "none"]
    /\ UNCHANGED <<agentUp, barrier, charged, candidates, unknown, decided, mayDelivered>>

\* pidfd poll: release on confirmed death only.
Release(w) ==
    /\ agentUp /\ wstate[w] = "dead" /\ w \in candidates \cup charged
    /\ charged' = charged \ {w}
    /\ candidates' = candidates \ {w}
    /\ unknown' = unknown \ {w}
    /\ UNCHANGED <<wstate, conn, buf, agentUp, barrier, decided, mayDelivered>>

\* The agent dies: its ledger is gone, its sockets close.
Crash ==
    /\ agentUp
    /\ agentUp' = FALSE
    /\ charged' = {} /\ candidates' = {} /\ unknown' = {}
    /\ decided' = [w \in Workers |-> "none"]
    /\ mayDelivered' = {}
    /\ conn' = [w \in Workers |-> IF conn[w] = "open" THEN "closed" ELSE conn[w]]
    /\ UNCHANGED <<wstate, buf, barrier>>

\* A new agent binds, then does bootstrap accounting before serving.
Restart ==
    /\ ~agentUp
    /\ agentUp' = TRUE /\ barrier' = TRUE
    /\ UNCHANGED <<wstate, conn, buf, charged, candidates, unknown, decided, mayDelivered>>

Bootstrap ==
    /\ agentUp /\ barrier
    /\ LET found == {w \in Workers : MapsShim(w)} IN
       /\ charged' = found /\ unknown' = found /\ candidates' = found
    /\ barrier' = FALSE
    /\ UNCHANGED <<wstate, conn, buf, agentUp, decided, mayDelivered>>

Next ==
    \/ \E w \in Workers : Ask(w) \/ Serve(w) \/ Read(w) \/ Timeout(w) \/ Load(w) \/ Die(w) \/ Release(w)
    \/ Crash \/ Restart \/ Bootstrap

Spec == Init /\ [][Next]_vars

\* ---- Properties ----

TypeOK ==
    /\ wstate \in [Workers -> {"unborn", "asking", "gotG", "active", "dormant", "dead"}]
    /\ charged \subseteq Workers /\ unknown \subseteq charged

\* The cap: at most N workers can hold or act on a grant.
Cap == Cardinality(Initialized) <= N

\* While a settled agent runs, every initialized worker is charged.
Covered == (agentUp /\ ~barrier) => Initialized \subseteq charged

\* A grant that may have been delivered stays charged until death.
NoRevoke == \A w \in mayDelivered : Live(w) => w \in charged
================================================================================
