---
title: Learn what a service's log usually holds on the user's machine
date: 2027-01-02
scope: local-server
status: Accepted
---

# Learn what a service's log usually holds on the user's machine

## Context

Every Kubernetes signal is a state of the cluster's cache. A service that runs and fails at its work
looks healthy there, and only its log says otherwise. What a log line means differs by service: an
entry that is a failure in one is routine in another, and a fixed list of bad words would be wrong in
both. Kubetail is public, so nothing it ships can name a user's services or what they write.

## Decision

**The user picks the services, and Kubetail learns each one's norm where it runs.**
`services/logwatch` tails at most `MaxWatches` workloads, all their containers, for as long as
Local-Server runs. `lib/logdetect` turns each error and warning into a pattern, its words with what
varies cut out, and learns for 24 hours which patterns a service writes and how many errors ten
minutes usually hold. It starts from the last 24 hours of the log the cluster still has.

**Three things are signs of a failure**: an entry of a pattern marked important, a pattern the norm
lacks, and more errors than three times the usual most. `agent/monitor/logsignals` is the monitor's
second integration over them: a target per watched service, three signals, and the same incidents,
alerts and triage as a cluster's.

**The user's mark outranks what was learnt.** An important pattern is a sign each time it is
written, while learning too. An unimportant one never is, and its entries count towards no burst.

**What was learnt is a JSON file per watch**, `<data>/server/log-watch/<watch id>.json`, owner-only.
It holds the patterns, a redacted sample of each and the marks. Removing the watch or its cluster
deletes it.

**Nothing is read while Kubetail is closed.** Every tail starts 24 hours back and goes on past the
last line read of each container. Neither a dropped connection nor a night with Kubetail closed
leaves a line unread. Time in which nothing was read makes the learning that much longer, so a log
the cluster has since rotated never looks like a quiet one.

## Alternatives considered

- **Rules or trained weights shipped with Kubetail.** They would state what one user's services write
  to every other user, and fit none of them.
- **Ask a model of every line.** A busy service writes more than a model reads, and every line would
  leave the machine with an outside one. Counting patterns costs nothing and runs on every line.
- **Watch every workload.** Each is a tail of its own against the kube-apiserver, and the quiet
  majority would learn nothing. The user knows which services matter.
- **Tables of `app.db`.** One service's state changes as one value and is read by no query. A file
  each keeps the writes of a busy log out of the database every screen reads.
- **Detect in the cluster.** It would run around the clock, and needs something installed there.

## Consequences

An error spike or a new failure of a watched service opens an incident with no rule written. The
first 24 hours report marked entries alone, unless the cluster still holds the day before. A service
that always fails teaches that failure as its norm, and only a mark says otherwise. Each watch costs
one open tail. A failure worded like an entry marked unimportant is silent.

## Revisit when

Users want services watched while their machine is off, which needs a reader in the cluster.
