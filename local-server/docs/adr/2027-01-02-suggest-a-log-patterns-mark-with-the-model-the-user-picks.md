---
title: Suggest a log pattern's mark with the model the user picks
date: 2027-01-02
scope: local-server
status: Accepted
---

# Suggest a log pattern's mark with the model the user picks

## Context

A service's log teaches Kubetail which entries are usual, not which ones matter
([ADR](2027-01-02-learn-what-a-services-log-usually-holds-on-the-users-machine.md)). The user's marks
say that, and a cluster's first day can bring hundreds of patterns to mark. A model can read an entry
and say what it means, and the log's text then reaches whoever runs that model.

## Decision

**A model suggests, and only the user marks.** `agent/logadvisor` asks of each new pattern nobody
marked whether it is important, not important, or important once it repeats
([ADR](2027-01-02-raise-a-log-entrys-importance-by-how-often-it-repeats.md)), and keeps the answer and its one-sentence reason beside the pattern.
A suggestion raises no incident and hides none.

**The user picks the model, from every connected provider, and none is picked at first.** The
setting is `logs.suggestions.model`, and Settings says that the entries go to that model's provider.
No provider is preferred, local or outside.

**A question is one pattern, with up to 20 the user marked in the same service**, so the answers
follow what the user said before. It names the fields the entry has. It carries no name of the service, its namespace or its cluster.
At most 120 are asked an hour, one at a time, errors before warnings and those before the rest, and what is
written most first, across every cluster being read. An entry below a warning is asked of once it
came ten times. A model that fails is asked again after a wait that
doubles up to half an hour.

## Alternatives considered

- **Let the model mark.** A wrong "unimportant" would silence a failure with nobody having seen it,
  and a log's text, which an attacker can write, would decide what is silent.
- **The triage's model.** A triage runs rarely and wants a strong model. A suggestion runs for every
  new pattern and wants a fast one. One setting for both would be wrong for one of them.
- **Suggest with a local model alone.** Many users have none, and one who sends an outside provider
  their chats can decide the same of their logs.
- **A decision model**, which answers a fixed question with a probability and writes no text. It is
  faster and cheaper, and speaks a protocol Kubetail has no client for. It can be a further choice
  in the same setting.

## Consequences

With no model the feature works whole, and the user marks unaided. A suggestion costs one short model
call per pattern, once. Where the model is wrong, the user's next marks correct it for what follows,
not for what it already suggested.

## Revisit when

Kubetail has a client for decision models.
