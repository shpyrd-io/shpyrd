---
id: shpyrd-spec-006
type: spec
title: How a Dockerfile build runs
status: active
date: 2026-11-30
related: [shpyrd-dec-003, shpyrd-spec-002, shpyrd-les-001]
governs: [internal/controller/dockerfile.go, pkg/buildpush]
---

## Why

A Dockerfile build runs the project's own commands. The platform keeps
those commands apart from the registry's credential: one step builds, and
another, which runs nothing of the project, saves the image
(shpyrd-dec-003). This document says what each step is given, what the
steps share, and which result the controller accepts.

## The steps

A build is one Job with one pod. Its steps run one after the other; a step
starts only when the one before it has ended.

| Step | Kind | Runs | Is given |
| ---- | ---- | ---- | -------- |
| `fetch` | init container, first | the platform's fetch script | the workspace volume, the report volume, the project's git credential when it has one |
| `build` | init container, second | BuildKit, with the project's Dockerfile | the workspace volume, BuildKit's state, the output volume, the trust bundle |
| `push` | the pod's container | the server's `build-push` command | the output volume (read-only), the report volume (read-only), the registry's credential when the registry has one, the trust bundle |

- The `build` step has no registry credential and no `DOCKER_CONFIG`. It
  writes the image as an OCI layout directory in the output volume. It
  neither reads a layer cache from the registry nor writes one, so a build
  runs every step of its Dockerfile.
- The `push` step is the push image (`SHPYRD_BUILD_PUSH_IMAGE`, by default
  the server image), started with arguments and no shell. It runs as a
  non-root user with a read-only root filesystem, no privilege escalation,
  no capabilities and the runtime's default seccomp profile.
- The pod mounts no service account token.
- The `build` and `push` steps share one volume, the output. The revision
  that `fetch` resolved is written to the report volume, which the `build`
  step does not mount.
- The trust bundle is given to both `build` and `push`. The `push` step is
  told the registry is plain HTTP only when the install says so.

When no push image is known, no Job is created and the build fails with a
message that names `SHPYRD_BUILD_PUSH_IMAGE`.

## The push command

`shpyrd-server build-push` uploads one image from an OCI layout directory to
the repository and tag its caller gives. It takes the destination from its
arguments alone.

It reads the build's output as data:

- only regular files inside the layout, with no links and no path that
  leaves it;
- every blob checked against the digest and size its descriptor declares,
  before anything is sent and again while it is uploaded;
- manifests, indexes and configs within a fixed size; a bounded number of
  descriptors and of nested indexes;
- exactly one image; an index that names no image is refused;
- no URL named in a descriptor is fetched.

It sends requests only to the destination repository on the destination
host. To obtain a token it also asks the token service the destination
registry names in its own challenge, for the destination repository only,
over HTTPS unless the registry is declared plain HTTP. It asks for no blob
of another repository.

On success it prints `<repository>@<digest>` and writes the build's report,
`{"image":"<repository>@<digest>","revision":"<revision>"}`, as the
container's termination message. The revision is the label `fetch`
recorded: at most 256 bytes of text with no control characters. A label
outside that is reported as empty; it never fails the build.

A failure says which side failed: `build output`, `registry` or
`configuration`. It exits 1 on a failed push and 2 on a bad command line,
and writes no report.

## The result the controller accepts

The controller reads the report from the `push` step. It accepts it only
when the image is the repository the Job was created to push to, followed
by `@sha256:` and a digest of 64 hexadecimal characters, and the revision is
a valid label. Any other report fails the build with a message that says
the platform could not save the image, and nothing is deployed.

A failed `push` step is a fault of the platform, not of the app: the
build's message says so and the failed step is recorded as `push`. A failed
`fetch` or a failed command of the Dockerfile reads as it did before.

## Jobs of the previous shape

A Job is not changed after it is created. One created before this shape,
with `fetch` as its only init container and `build` as its container,
keeps running to its end. The controller reads its report from the `build`
container, with the same check of the repository and digest, and words its
failures as before.

## What remains

- A build does not reuse layers of the previous build of the same project.
- A registry that hands out upload addresses outside its `/v2/` paths, on
  its own host, is followed there.
- On a real cluster, the end-to-end run of the continuous integration is
  what shows a Dockerfile project built, saved and released.
