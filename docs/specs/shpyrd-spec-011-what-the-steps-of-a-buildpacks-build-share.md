---
id: shpyrd-spec-011
type: spec
title: What the steps of a buildpacks build share
status: active
date: 2026-12-28
related: [shpyrd-spec-006, shpyrd-spec-008]
governs: [pkg/buildtrust]
---

## Why

A buildpacks build is a pod made by kpack. Its first step, `analyze`, writes
down the base image and the project's previous image. Its last step, `export`,
makes the image from what it reads there. Between them, `build` runs the
project's own commands. Which images a build starts from is the platform's
choice, so the steps between read it and do not write it.

## The analysis

The webhook on build pods gives the analysis, `analyzed.toml`, a volume of
its own, `shpyrd-analysis`, mounted at `/shpyrd/analysis`.

| Step | Its access |
| ---- | ---------- |
| `analyze`, `restore`, `export` | write; the file is named in their arguments |
| `detect`, `build` | read only; the file is named in `CNB_ANALYZED_PATH` |
| any other | none |

The layers, the source and the report stay where kpack puts them.

## The cluster's API

No step of a build calls the cluster's API, and `build` runs the project's
own commands, so a build pod has no token for it: the webhook takes out the
one the API server mounts, whatever service account the pod has, and turns
the mount off on the pod. A token made for another service, which names it as
its audience (a cloud's registry, for one), stays. This is true of kpack's
rebase too.

## A pod with other steps

The webhook knows the steps of the kpack version the platform installs. A
build pod is refused, and its build ends with the message, when one of the five steps is missing
or repeated, or when a step names the analysis in a way the webhook does not
expect. It never runs as it came. A pod without a `build` step, such as
kpack's rebase, has no analysis and is not refused.

## When kpack is updated

A test holds the installed version and the version of the build pod in
`pkg/buildtrust/testdata` together. With a new kpack, make that file again
from its `Build.BuildPod`, for a build that has a previous image and a
registry cache, and read what each step does with the analysis.

## Upgrade

A build that is running when the platform is updated ends as it began. The
next one has the volume. Nothing is rebuilt.
