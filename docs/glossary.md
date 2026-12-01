---
id: shpyrd-glo-001
type: glossary
title: Glossary
status: active
date: 2026-12-01
related: [shpyrd-dec-001, shpyrd-dec-002, shpyrd-spec-001, shpyrd-spec-002, shpyrd-spec-003, shpyrd-spec-004, shpyrd-spec-007, shpyrd-spec-008]
---

Terms specific to this repository, in alphabetical order. Terms shared by
several repositories are defined in the workspace and only referenced here.

**Access token (of a connection).** The short-lived credential the platform
gives an assistant for a connection. It is accepted at the workspace's MCP
endpoint only, and only while its connection is live. See shpyrd-spec-007.

**Builder (of a project).** The image a project that composes its build is
built with, made by the build system from the buildpacks the project uses
and saved in the project's own builder repository,
`<app repository>/builder`. See shpyrd-spec-003.

**Builder pruning.** The removal, by the controller, of the old time tags
of a project's builder repository, so that the registry's garbage
collection can remove the builders no longer in use. See shpyrd-spec-003.

**Catalog.** The repository of entry folders, published as an index the
server reads, from which projects are made. See shpyrd-spec-001.

**Connection (of an assistant).** What a person grants an assistant when
they consent to it using their workspace: a refresh token and the access
tokens issued from it, for one registered client. The person or the client
can cut it. See shpyrd-spec-007.

**Entry.** One application of the catalog: a folder with a `shpyrd.yaml`
that says what it is, where its code is, how it runs and what it asks.

**Front door.** An ingress controller through which requests enter the
cluster. The external front door serves the public hostnames; the internal
front door serves internal names and, when the platform is exposed
internally, the platform's own hostnames. See shpyrd-dec-002.

**Moved address.** An address a workspace had before it changed its
address. Requests to it are redirected for a time, and until that redirect
expires the name still belongs to the workspace. See shpyrd-spec-004.

**Overlay.** The files beside an entry's `shpyrd.yaml`, laid over the
checkout before a Dockerfile build.

**Own repositories (of a project).** The repositories of the platform
registry that belong to one project: the one its builds are pushed to, the
repositories under it, and its build cache repository. They are recorded on
the project's namespace. See shpyrd-spec-008.

**Platform registry.** The registry the platform pushes built images to.
See shpyrd-spec-008.

**Push step.** The last step of a Dockerfile build: the server's
`build-push` command, which uploads the image the build step wrote and
reports its digest. It runs nothing of the project. See shpyrd-spec-006.

**Refused host.** A host in a project's `spec.domains` that the project may
not serve: it is owned by another workspace, is a name of the platform, or
is not a valid hostname. See shpyrd-spec-004.

**Registry maintenance.** The time the in-cluster registry is read-only
for a garbage collection, told by a mark the collector writes. Builds wait,
or run again, instead of failing. See shpyrd-spec-002.

**Shared repositories.** The repositories of the platform registry that
the platform publishes for every project's builds. See shpyrd-spec-008.

**Version (of an entry).** The entry's folder (its digest) together with the
commit of the code, resolved when the catalog was published. Not to be
confused with a *release*, which is the project's own deploy. See
shpyrd-dec-001.

**Verified domain.** A custom domain a workspace has proven it controls.
The domain and every name under it belong to that workspace, unless a name
under it was verified by another. See shpyrd-spec-004.
