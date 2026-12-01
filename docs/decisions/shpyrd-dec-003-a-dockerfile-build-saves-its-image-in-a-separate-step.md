---
id: shpyrd-dec-003
type: decision
title: A Dockerfile build saves its image in a separate step; the step that runs BuildKit holds no registry credential
status: accepted
date: 2026-11-30
related: [shpyrd-spec-006, shpyrd-spec-002]
governs: [internal/controller/dockerfile.go, pkg/buildpush]
---

## Context

- A Dockerfile build runs commands the project wrote. The platform's rule
  for a build is that a step which runs the project's code is given only
  what belongs to that project. The git credential follows it: it is
  mounted in the fetch step alone. In a buildpacks build the step that runs
  the project's code is not given the registry's credential.
- A Dockerfile build is to follow the same rule for the registry's
  credential, which is the platform's and serves every project.
- BuildKit can push an image, and keep a layer cache in a registry, only
  when it is given that registry's credential.

## Decision

A Dockerfile build has three steps that run one after the other
(shpyrd-spec-006):

- `fetch` gets the source;
- `build` runs BuildKit with no registry credential and writes the image as
  an OCI layout in a volume;
- `push`, the server's own `build-push` command in a container with no
  shell, uploads that layout and reports the digest.

The `push` step runs nothing of the project. It reads the layout as data
and takes its destination from the controller alone. The controller accepts
a result only for the repository the Job was created for.

The layer cache in the registry is given up for now: BuildKit can only use
it with the credential.

## Alternatives considered

- **BuildKit's process sandbox, with BuildKit still pushing.** The rule
  above would not hold: BuildKit would keep the credential. It also needs
  settings (`procMount`, user namespaces or a privileged pod) that not
  every supported cluster allows.
- **A credential per project.** It limits what a credential reaches
  wherever it is used, and is worth doing for the registry the platform
  runs. It does nothing for a registry the platform does not run, and it
  changes the installer, the registry and running clusters. It does not
  replace this decision.
- **A third-party tool image for the push.** One more image every project
  namespace must pull, a shell or a new report format, and code the
  platform does not test reading the build's output.
- **A second BuildKit that builds from the layout and pushes.** A build
  that starts from an image acts on that image's configuration, so the
  step would no longer treat the project's output as data only.
- **Uploading the build's output to the server, which pushes.** No
  credential in the pod at all, at the price of a new upload endpoint for
  very large bodies and of image data passing through the server.
- **Two containers running at the same time, with a marker file.** Ordering
  by init containers needs no protocol between the steps, and the push step
  reads a volume nobody is writing.

## Consequences

- A Dockerfile build runs every step of its Dockerfile each time, until a
  cache that does not need the credential in the build step is added. Large
  builds take longer and may reach the build deadline.
- A Dockerfile can no longer use, as a base image, a private image stored
  in the platform's registry.
- The build writes its image to the node's disk before it is uploaded, so a
  build uses more disk.
- Built images carry OCI media types.
- An install must be able to pull the push image in project namespaces. It
  defaults to the server image; `SHPYRD_BUILD_PUSH_IMAGE` names another.
- A Job created before the upgrade keeps its previous shape until it ends,
  and its result is still read. A controller rolled back to the previous
  version does not read the result of a Job in the new shape; deploying
  again fixes that.
