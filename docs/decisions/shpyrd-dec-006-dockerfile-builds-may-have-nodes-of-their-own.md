---
id: shpyrd-dec-006
type: decision
title: Dockerfile builds may have nodes of their own
status: accepted
date: 2026-12-28
related: [shpyrd-spec-013, shpyrd-dec-003]
governs: [internal/controller/dockerfile.go, pkg/install/pools.go]
---

## Context

- Rootless BuildKit makes user namespaces and mounts, which the runtime's
  default seccomp and AppArmor profiles refuse. Its container runs without
  them.
- Instances and buildpack builds run with every restriction.
- A cluster already tells its nodes apart by the `shpyrd.io/pool` label.

## Decision

An operator may name a pool for Dockerfile builds alone. It is off unless
named: a small install keeps one kind of node. A node selector places the
builds, and a taint on the pool's nodes keeps everything else away. The
installer refuses a pool whose nodes lack it.

The Terraform for Oracle Cloud makes the pool with small machines, on which
one build fits at a time. OKE sets no taint on a node pool, so each node's
kubelet registers with it, as on the apps pool with the registry's.

## Alternatives considered

- **Every build there.** Buildpack builds have an instance's restrictions,
  and are most of the builds: a larger pool for no gain.
- **Selectors alone.** Most pods name a pool, but not all: short jobs of the
  platform and of charts run wherever there is room, and the next one
  written may forget to. The taint does not depend on them.
- **A machine per build.** Nothing is shared at all, and each build waits
  minutes for its machine.
- **A sandboxed runtime (gVisor, Kata).** It would keep builds apart on any
  node. The managed clusters do not offer one that BuildKit runs in without
  changing the nodes.

## Consequences

- One node more to pay for while the pool is on, building or not.
- When the pool is full a Dockerfile build waits, also when the apps pool
  has room.
