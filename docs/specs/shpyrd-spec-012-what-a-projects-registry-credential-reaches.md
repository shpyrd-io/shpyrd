---
id: shpyrd-spec-012
type: spec
title: What a project's registry credential reaches
status: active
date: 2026-12-28
related: [shpyrd-spec-002, shpyrd-spec-006, shpyrd-spec-008, shpyrd-dec-005]
governs: [pkg/registrygate, internal/controller/registry.go, deploy/components/registry]
---

## Why

A project's builds push images to the platform registry, and its instances
pull them. The credential they do it with is in the project's namespace. It
reaches the project's own images there, and nothing of another project.

## The credential

Every project has its own, in the Secret `shpyrd-registry` of its namespace.
Its user name carries the project's repositories (shpyrd-spec-008) and its
password is made from the name and a key only the platform has. It does not
expire: an instance may need to pull its image at any time.

| Repository | The project's credential may |
| ---------- | ---------------------------- |
| the project's images, and repositories under them | read and write |
| the project's build cache, and repositories under it | read and write |
| the shared repositories (`shpyrd/builder`) | read |
| any other, and the list of repositories | nothing |

An upload may take a layer from another repository only when the credential
may read that repository. Otherwise the layer is uploaded.

The platform has a credential of its own, in the system namespace, that
reaches every repository. No project's namespace has it.

## The gate

The registry has no rule of its own for who reaches which repository. A
container beside it in the same pod, the gate, takes every request. For a
project's credential it applies the table and asks the registry with the
platform's. Any other request it hands on untouched, and the registry judges
it as it always did. The registry itself answers only inside its pod.

| Request with a project's credential | Answer |
| ----------------------------------- | ------ |
| the password is not the name's | 401 |
| the table does not allow it, or the path is not one of the registry's | 403 |

## When a project gets it

| The registry | A project's Secret |
| ------------ | ------------------ |
| has no gate | the platform's credential |
| has the gate, on every replica | the project's |
| is being changed | stays as it is; a project without one gets its own |

When the gate arrives every project is given its credential, without a new
release. The platform's credential goes on working at the registry, so a
build under way ends as it began. The operator then replaces the platform's
credential, which projects had until then.

The Secret keeps a credential for another registry only while an image of
the project's is on it.

## Limits

- A registry the platform does not run (a cloud provider's) has no gate:
  every project has the credential the operator gave.
- The credential of a project that is gone still opens the gate for its
  repositories, which are given to no other project. Changing the key ends
  it.

## Changing the key

The Secret `registry-project-key` holds the key as `key`. The gate accepts
the credentials of every key in the Secret; the platform makes them with
`key`. To change it without a failed pull: add the new one as `next`, wait
two minutes, then make it `key` and the old one `previous`, and remove
`previous` once every project's Secret is written.

## An install from a development build

A development build of the CLI installs the released server image, which may
not have the gate. It leaves the gate out unless the server image is named.
