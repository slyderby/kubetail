---
title: Refuse foreign hosts in kubetail serve
date: 2026-12-30
scope: cross-cutting
status: Accepted
---

# Refuse foreign hosts in kubetail serve

## Context

`kubetail serve` runs the Dashboard on the user's machine, on `localhost:7500`, with `auth-mode: auto`. Every request runs as the kubeconfig's user, so the listener's address is what keeps others out.

A web page can get past that address with DNS rebinding: it loads from its own domain, then points that domain at `127.0.0.1`. The browser still sees one origin. The page can read the CSRF token from `/api/auth/session`, `Sec-Fetch-Site` is `same-origin`, and `Origin` matches `Host`. The [two CSRF layers](2026-11-09-defend-against-csrf-in-two-layers.md) stop other origins, so they do not apply. The request's `Host` is the one thing that differs: it carries the page's domain.

Chrome and Firefox now restrict requests from public pages to loopback addresses. Older versions and other browsers do not all do so.

## Decision

`config.Config` has `AllowedHosts`. When it is not empty, `allowedHostsMiddleware` (`dashboard/pkg/app/middleware.go`) answers 403 on every route unless `httphelpers.IsAllowedHost` accepts the request's `Host`: an IP address, `localhost`, a name under `.localhost`, or a listed name. The port is not compared.

`kubetail serve` lists its `--host` value (`allowedHosts` in `cli/cmd/serve.go`), with or without `--in-cluster`. It lists nothing when `--host` is empty or an address that is not loopback, and then any `Host` passes.

An IP address passes because rebinding needs a domain name. Browsers resolve `localhost` and the names under it to loopback themselves.

## Alternatives considered

- **Rely on the browsers' local network restrictions.** Not every browser has them, and a user can grant the permission.
- **Check every bind address.** A user who binds to `0.0.0.0` reaches the machine by names that only their network's DNS holds. The server cannot know them, and refusing them would break those setups.
- **Decide by `config.Environment`.** `--in-cluster` runs the `cluster` environment on a loopback address, and a deployed Dashboard may bind to loopback behind a sidecar proxy that passes the public `Host` on.
- **A config key for the names.** No setup is known to need one beside `--host`.
- **Check `Host` on the authenticated routes alone.** A route added to `root` later would miss the check.

## Consequences

A page on a rebound domain gets no CSRF token and no data from `kubetail serve`.

A reverse proxy on the same machine that passes its own `Host` on gets a 403. It has to send `localhost`, or `kubetail serve` has to run with `--host` set to that name.

`kubetail serve` on an address other machines can reach is not covered, nor is a Dashboard in the cluster that a user reaches through `kubectl port-forward`.

## Revisit when

A setup needs a second name, or the Dashboard in the cluster needs the same check. `AllowedHosts` can then become a config key.
