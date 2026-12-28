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

An app in maintenance, or one that waits for a resource, is given its
credential too.

The Secret keeps a credential for a registry the platform used before only
if the project had it already, and while a release of the project's is
there. Naming an image of such a registry gives nobody its credential.

A project whose repositories are not known just now keeps what it has until
the next try. One whose record belongs to another project, or cannot be
read, has no credential until the operator settles it.

## Limits

- A registry the platform does not run (a cloud provider's) has no gate:
  every project has the credential the operator gave.
- The credential of a project that is gone still opens the gate for its
  repositories. They are given again only to a project made in the same
  workspace with the same name, which has the same credential. Changing the
  key ends it.
- An app that ran an image outside its project's repositories before this
  rule goes on running. A new instance of it cannot pull that image.
- A project whose Secret was deleted, or that is restored from a backup, has
  no credential for a registry the platform used before. It has to be
  deployed again to run an image that is only there.
- When the gate is taken out, a project's credential stops working until its
  Secret is written again, a moment later.

## Changing the key

The Secret `registry-project-key` holds the key as `key`. The gate accepts
the credentials of every key in the Secret; the platform makes them with
`key`. To change it without a failed pull: add the new one as `next`, wait
two minutes, then make it `key` and the old one `previous`, and remove
`previous` once every project's Secret is written.

## The image of the gate

The gate is a command of the server image, so it is installed only with an
image that has it:

| The server image | The gate |
| ---------------- | -------- |
| not named, and the CLI is a release | installed |
| not named, and the CLI is a development build | left out: it installs the released server |
| named: the public image, tagged as a release as new as the CLI or newer | installed |
| named: the public image in any other way (older, by digest alone, `latest`), or to a development build | left out |
| named: an image of the operator's own | installed; it has to be built from a version that has the gate |

A cluster that has the gate keeps it, with the image it runs, when an
install would leave it out for one of these reasons. To give it another
image, name one in `SHPYRD_REGISTRY_GATE_IMAGE` for that run. Only
`SHPYRD_REGISTRY_GATE=false` takes it out, and it stays out until the
setting is `true` or empty again.
