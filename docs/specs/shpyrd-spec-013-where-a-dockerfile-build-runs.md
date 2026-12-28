---
id: shpyrd-spec-013
type: spec
title: Where a Dockerfile build runs
status: active
date: 2026-12-28
related: [shpyrd-spec-006, shpyrd-dec-006]
governs: [internal/controller/dockerfile.go, pkg/install/pools.go, pkg/install/autoscaler.go, contrib/oci/terraform/cluster.tf]
---

## Why

A Dockerfile build runs the project's own commands with fewer of the usual
restrictions than an instance has: BuildKit needs them lifted to work
without root. An operator may give these builds machines of their own, away
from the machines that run apps.

## The build pool

`SHPYRD_BUILD_POOL` names a node pool, as the other pool settings do: the
value of the nodes' `shpyrd.io/pool` label.

| `SHPYRD_BUILD_POOL` | A Dockerfile build runs on |
| ------------------- | -------------------------- |
| empty (the default) | the apps pool, or anywhere on a cluster without pools |
| a pool | that pool's nodes, and nowhere else |

Buildpack builds, release commands and one-off runs stay on the apps pool:
they run under the same restrictions as an instance.

Nothing else runs on the build pool but the DaemonSets that tolerate every
taint (the network, the disks, the registry's certificate, the node
figures). Its nodes carry the pool's label as a taint too
(`shpyrd.io/pool=<pool>:NoSchedule`), and only a Dockerfile build tolerates
it: a pod that asks for no pool in particular stays off them.

## What the installer refuses

- A build pool that is also the apps, platform or data pool.
- A build pool with no node, or with a node that has not the taint.
- A size for the autoscaler with no node, or with more at least than at most.

It refuses before it changes anything.

## Growing and shrinking

Where the cluster autoscaler runs, `SHPYRD_BUILD_NODE_POOL_ID` has it size
the build pool too, between `SHPYRD_BUILD_NODE_MIN_COUNT` (1 unless set) and
`SHPYRD_BUILD_NODE_MAX_COUNT` (3 unless set). Without it the pool keeps the
size it was made with.

The autoscaler does not remove a node while a Dockerfile build runs there,
on any pool: a build that is moved is a build that failed.

## Limits

- A build waits when the pool has no room, and the wait counts towards the
  time a build may take. A build stopped at that time says so.
- Builds of different projects share the pool's nodes, one after another,
  and at the same time when a node has room for two.
