---
title: Raise a log entry's importance by how often it repeats
date: 2027-01-02
scope: local-server
status: Accepted
---

# Raise a log entry's importance by how often it repeats

## Context

One refused login is routine, and two hundred of one user in five minutes are somebody guessing a
password. The norm Kubetail learns
([ADR](2027-01-02-learn-what-a-services-log-usually-holds-on-the-users-machine.md)) does not tell the
two apart: the entry is known, and it is often written below a warning, where nothing is counted. An
important mark reports every wrong password, and an unimportant one hides the attack. Such rules are
usually written by hand in a configuration file, which most users never do.

## Decision

**A pattern's rule holds a mark for one entry alone and steps for many.** A step says how many
entries within how long raise the pattern to *suspicious*, *warning* or *important*, each higher than
the one before. Suspicious is only shown. Warning opens an incident, and Important makes that
incident critical. A step holds for 10 minutes after the last entry that came to it.

**A rule can count each value of a field apart.** The fields are the entry's own JSON or `key=value`
ones, and an address or an e-mail in its words. Forty wrong codes of one user are then not the forty
of a whole town.

**The user writes no file and looks up no number.** The steps are set in the entry's own window, and
start from what the log usually holds: Kubetail reads the pattern's last day back, and shows what the
rule would have found in it. A rule is saved in the service's file, or, for every service that writes
the entry, in `<data>/server/log-watch/rules.json`. A service's own rule outranks a shared one.

**Entries below a warning are patterns too**, in a store of their own that holds 500 a service and
forgets those without a rule first. None is a sign of a failure but by its rule.

**One surge is one incident.** An observation carries a severity, and one above the incident's raises
it. A raised incident notifies again, once for each severity: the quieter alert said nothing of what
it is now. An incident never falls.

**A model may say that an entry matters once it repeats, and by which field to count it.** It names
no number, since it does not see how often the service writes, and its answer only fills the window
in.

## Alternatives considered

- **Learn the surge of every pattern.** A release, a retry or a busy hour is a surge as well, and
  Kubetail would report each to everybody.
- **An incident per step.** One attack would open three, each with its own alert and triage.
- **A file the user writes, or a query language.** Both can say more than three steps and a field,
  and both keep the feature from whoever does not learn them.
- **Let the model pick the numbers.** It would guess what Kubetail can count.

## Consequences

A rule belongs to its pattern: where a service changes an entry's words, the rule stays
with the old ones. Masking each info entry costs about 20 microseconds. A rule counts from when it is
set. A service's file now holds the values a rule counts by, such as a user's id, for as long as the
rule's longest step, and the last that came to each step.

## Revisit when

Users ask for a rule over two kinds of entry, such as many refused logins and then one that succeeds.
