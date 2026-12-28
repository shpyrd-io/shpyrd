---
id: shpyrd-spec-014
type: spec
title: Which platform services a project reaches
status: active
date: 2026-12-28
related: [shpyrd-spec-012]
governs: [pkg/install/platform_doors.go, internal/controller/isolation.go]
---

## Why

A project's pods may open connections to the platform's namespaces, since
some of what runs there serves them: names, the front doors, databases,
buckets, the registry. Other services there answer the platform alone. They
refuse a project themselves, on the receiving side.

## Who answers whom

| Namespace | A project's pods reach |
| --------- | ---------------------- |
| `monitoring` | nothing but the admission webhook |
| `opencost` | nothing |
| `keda` | nothing but the admission webhook and the metrics API |
| `cert-manager` | nothing but the admission webhooks |

The platform's own namespaces, the nodes and the Kubernetes API reach
everything there, as before. A request for an app that sleeps arrives
through a front door, which decides who may open the app and says who it
is; nothing else takes a request to the part that wakes it.

The webhooks and the metrics API stay open to any caller, because on some
clusters the Kubernetes API calls from an address of the pods' own range.
They answer only what the Kubernetes API asks.

## How

The installer writes one NetworkPolicy, `shpyrd-platform`, in each of these
namespaces, with every component it installs there. A project is told by
the label its namespace carries, which its people cannot change.

Without the pods' range (`SHPYRD_POD_CIDR`) no policy is written: the nodes
could not be told from the projects, and the platform would refuse its own.

A cluster whose network enforces no NetworkPolicy is not protected by this,
as it is not by the projects' isolation; `cluster init` warns of it.
