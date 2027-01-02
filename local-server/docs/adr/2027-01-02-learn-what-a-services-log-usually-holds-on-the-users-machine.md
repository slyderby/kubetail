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

**Kubetail reads the log of every service of a cluster, and learns each one's norm where it runs.**
`services/logwatch` tails every Deployment, StatefulSet and DaemonSet that has a pod, all their
containers, at most `maxServices` of them in a cluster, for as long as Local-Server runs. The
cluster's cache says which there are, so a new service is read and a removed one let go with nobody
picking either. `lib/logdetect` turns each error and warning into a pattern, its words with what
varies cut out, and learns for 24 hours which patterns a service writes and how many errors ten
minutes usually hold. It starts from the last 24 hours of the log the cluster still has.

**A cluster is read from the first time the user opens its Logs page**, and until they pause it
there. The page is the dashboard's, beside Events, and holds the filter and the rules. Settings holds
no entry and no list of services. A pause keeps what was learnt.

**Three things are signs of a failure**: an entry of a pattern marked important, a pattern the norm
lacks, and more errors than three times the usual most. A rule of the user's adds a fourth, an entry
that repeats ([ADR](2027-01-02-raise-a-log-entrys-importance-by-how-often-it-repeats.md)).
`agent/monitor/logsignals` is the monitor's
second integration over them: a target per cluster, a signal each, and the same incidents, alerts and
triage as the cluster's state has.

**The user's mark outranks what was learnt.** An important pattern is a sign each time it is
written, while learning too. An unimportant one never is, and its entries count towards no burst.

**What was learnt is a JSON file per service**, `<data>/server/log-watch/<id>.json`, owner-only. It
holds the patterns, a redacted sample of each and the marks. It goes with the cluster, or 7 days
after the service's last pod, so a service scaled to nothing for a night keeps its norm.

**Nothing is read while Kubetail is closed.** Every tail starts 24 hours back and goes on past the
last line read of each container. Neither a dropped connection nor a night with Kubetail closed
leaves a line unread. Time in which nothing was read makes the learning that much longer, so a log
the cluster has since rotated never looks like a quiet one.

## Alternatives considered

- **Rules or trained weights shipped with Kubetail.** They would state what one user's services write
  to every other user, and fit none of them.
- **Ask a model of every line.** A busy service writes more than a model reads, and every line would
  leave the machine with an outside one. Counting patterns costs nothing and runs on every line.
- **Let the user pick the services.** A failure nobody expected is in the service nobody picked, and
  the cluster the window shows already says whose logs are meant.
- **Read every cluster from the start.** Opening Kubetail would put a tail per service on clusters
  the user only passes through.
- **Tables of `app.db`.** One service's state changes as one value and is read by no query. A file
  each keeps the writes of a busy log out of the database every screen reads.
- **Detect in the cluster.** It would run around the clock, and needs something installed there.

## Consequences

An error spike or a new failure of any service opens an incident with no rule written. The first 24
hours report entries with a rule alone, unless the cluster still holds the day before. A service that
always fails teaches that failure as its norm, and only a mark says otherwise. Each service read
costs one open tail, and its whole log crosses the network once. A failure worded like an entry
marked unimportant is silent. Jobs, bare pods and a custom controller's pods are not read.

## Revisit when

Users want logs watched while their machine is off, or a cluster is too large to tail from one, which
needs a reader in the cluster.
