---
id: shpyrd-dec-005
type: decision
title: A gate beside the registry limits each project's credential
status: accepted
date: 2026-12-28
related: [shpyrd-spec-012, shpyrd-dec-003]
governs: [pkg/registrygate, deploy/components/registry]
---

## Context

- The registry the platform runs (Distribution) knows users and passwords,
  and has no rule for who reaches which repository.
- The clients are the nodes' container runtimes, kpack, the buildpacks
  lifecycle and the platform's own push step. All speak HTTP Basic with the
  credential of a Secret.

## Decision

A small reverse proxy, a command of the server image, runs beside the
registry in its pod and judges each project's request by repository
(shpyrd-spec-012). Projects' credentials are made from a key and stored
nowhere but in the projects' Secrets. Requests with the platform's
credential pass through it unchanged.

## Alternatives considered

- **Distribution's token authentication, with a token server.** It has the
  rule built in. Every client would first call the token server: the nodes'
  runtimes would have to trust its certificate too, and no image could be
  pulled while the server is away, the server's own dependencies included.
- **A user per project in the registry's password file.** The registry
  would tell projects apart and still let each reach everything.
- **A registry per project.** A process and storage for each, and shared
  layers stored many times.
- **Another registry product with projects of its own.** A database and
  several services more to run, for one rule.
- **A list of credentials the gate reads.** One more thing to keep in step
  with the projects, and to lose. A name that proves itself needs none.

## Consequences

- The gate is on the path of every pull and push. It runs in each replica
  of the registry, holds no state and asks nothing of the cluster.
- The registry's pod needs the server image.
- One project's credential cannot be ended alone; the key ends all.
