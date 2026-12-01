---
id: shpyrd-spec-008
type: spec
title: Which images a project runs from the platform registry
status: active
date: 2026-12-01
related: [shpyrd-spec-003, shpyrd-spec-004, shpyrd-spec-006]
governs: [pkg/imagescope, pkg/api/image_scope.go, internal/controller/image_scope.go]
---

## Why

The platform registry holds the images the platform builds, one repository
per project. A project also may deploy an image it did not build here, by
naming it. This document says which images of the platform registry a
project may run, where the rule is applied, and what a person sees when an
image is refused.

## The rule

From the platform registry, a project runs only:

- images of its own repositories: the repository its builds are pushed to,
  `apps/<workspace key>/<app name>`, the repositories under it (its builder
  repository, shpyrd-spec-003), and its build cache repository,
  `build-cache/<workspace key>/<app name>`;
- images of the shared repositories, which the platform publishes for
  every project's builds.

An image on any other registry host is not judged by this rule.

One function, `imagescope.Classify`, decides whether a reference is on the
platform registry and whether it is within a set of repositories. The API
and the controller both call it. It gives the same answer for a reference
with a tag, with a digest or with both, and with the host in any letter
case. Repositories are compared by whole path parts. A reference that
cannot be read but names the registry's host is on the registry and within
nothing.

## The repositories recorded for a project

A project's own repositories are recorded on its namespace, in the
annotation `shpyrd.io/image-repositories`.

- A project created through the API has the record from its creation.
- For a namespace without the record, the controller writes it once.
- Nothing derived from the App changes it afterwards: not its labels, its
  id or its slug.
- A record is never given to a second namespace. An App whose repositories
  are recorded for another project fails, with a message that says to
  contact the platform operator.
- A record that cannot be read refuses: the API answers 502, the controller
  fails the App.

The controller builds and pushes for an App only into the repository
recorded for its namespace. An App whose computed repository differs is not
built, and its status says so.

## What the API answers

Every assignment of `spec.image` in `pkg/api` goes through `setSpecImage`,
and the image is judged before it is written; a test fails when another
file of the package assigns the field. Any change of an App made through
`mutateApp` is judged too.

| Request | An image outside the rule |
| ------- | ------------------------- |
| Deploy with an image | 400, the App unchanged |
| Rollback to a release | 400, the App unchanged; the release's image must be of the project's own repositories or on another host |
| One-off run | 400, no pod created |
| Restore of a project archive | refused; the restored project keeps no such image; only the project's own repositories are accepted |
| Recovery of a failed restore | refused when the original image is outside the project's own and the shared repositories; the operation stays recorded |

The answer says which images the project may deploy and names its own
repository. It names no other project and does not repeat the refused
reference.

## What the controller does

The controller applies the rule to every App, whatever wrote it.

- For an App whose image is outside the rule, no Deployment, release Job or
  other workload is created or updated to that image, and no registry read
  is made for it. What was running is left as it was.
- The App's phase is `Failed`, its `Built` and `Ready` conditions carry the
  reason `ImageNotAllowed`, and its message says which images the project
  may run.
- With the image changed to an allowed one, the App is rolled normally on
  the next reconcile.
- A previous release whose image is outside the project's own repositories
  is never used: not as the release to fall back to, and not for a rollback.
  A rollback to it is not carried out, and the status says so.

## Upgrade

An App that already names, on the platform registry, an image outside its
project's repositories shows as failed after the upgrade. Its workloads
keep running as they were; deploying an allowed image clears it.
