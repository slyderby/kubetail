---
title: Dial the user's own OpenAI-compatible server at the address they save
date: 2026-12-30
scope: local-server
status: Accepted
---

# Dial the user's own OpenAI-compatible server at the address they save

## Context

Ollama is the one local model server Kubetail reaches, at the address `OLLAMA_HOST` names
([ADR](2026-12-01-keep-ollama-off-until-the-user-turns-it-on.md)). oMLX, LM Studio, llama.cpp and
vLLM are local servers too. Each speaks Chat Completions and lists its models at `GET /models`, on
a port of its own, and some ask for an API key. They share no environment variable that names the
address, and none states in its list whether a model takes tools.

## Decision

**One row, `openai-compatible`, is a server of the user's.** It is last of the table
(`catalog/openaicompatible.go`), on Chat Completions, with no base URL and no key variable. The
user saves its address, whether its models take tools, and a key if the server asks for one, in one
form and one mutation (`modelProviderEndpointSave`). Together the address and the tools choice are
the provider's **endpoint**.

**It is sent nothing until its address is saved.** The address is the row
`model_providers.openai-compatible.endpoint` of `settings`. `settings.EndpointBaseURL` reads what
the user typed: no scheme is http, no path is `/v1`, and a wildcard host dials loopback. An address
with credentials, a query or a fragment is refused whole. The form warns that http to another
machine is unencrypted; it does not refuse it.

**A key belongs to the server it was saved for.** Its keyring entry carries that server's `origin`:
scheme, host and port. A save that moves the address to another origin with no new key deletes the
saved one, and a launch that finds an entry for another origin deletes it. The key is written
before the address, so a save that stops halfway leaves an entry the next launch deletes. The key
may be of any length, since a local server's is often a short word the user chose. With no key the
request goes unsigned, and a `401` to it is `KeyNeeded`.

**The catalog is what the server lists.** Each model is served at the user's address. One whose
`model_type` is a kind that does not chat (oMLX states it) is left out, and one of an unknown kind
is kept. The context window is `max_model_len` where the server states it, else unstated. A read
that fails names its kind of failure, never the address.

**Whether its models take tools is the user's word**, on by default, for every model of the server.

**Every save moves the credential's generation**, so bindings made before it end and the catalog is
read again.

## Alternatives considered

- **A preset per server: oMLX, LM Studio, llama.cpp, vLLM.** They differ in the default port alone,
  so each would be a row to maintain for a number the user can type.
- **Several servers of the user's.** Every provider is one row with one keyring entry; a list needs
  ids the user makes, and ends that. One server covers the need today.
- **An environment variable for the address.** No such variable is shared by these servers, and
  `OPENAI_BASE_URL` set for other tools would send them chats the user did not choose to send.
- **Moving `OLLAMA_HOST` to this row.** Ollama's own API says which models take tools and which run
  in its cloud. The OpenAI one says neither.
- **Refusing http to a remote host.** Servers on a home or office network rarely have a
  certificate, and `OLLAMA_HOST` is honoured the same way.
- **Keeping the key when the address moves.** A mistyped or planted address would receive it.
- **A probe that asks each model to call a tool.** It loads every model the server lists, which on
  one machine takes minutes and most of its memory.

## Consequences

Any server that speaks Chat Completions works with no code of its own. One that lists models with
no kind also lists its embedding models, and a send to one of those is refused by the server. A
model that takes no tools fails its turn until the user turns tools off, which turns them off for
the server's other models. A server that is down warns and is retried, as any provider's failed read
is. A chat goes to whatever address the user saves, which the provider's row names.

## Revisit when

Users ask for two such servers at once, or the servers agree on a field that says a model takes
tools.
