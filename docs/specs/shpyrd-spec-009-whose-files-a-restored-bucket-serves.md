---
id: shpyrd-spec-009
type: spec
title: Whose files a restored bucket serves
status: active
date: 2026-12-28
related: [shpyrd-spec-008]
governs: [pkg/bucketscope, pkg/api/project_archive_scope.go, pkg/api/project_archive_restore.go, internal/controller/objectbucket_controller.go]
---

## Why

A project archive carries a bucket by reference unless it was exported with
files: it names the bucket, and the files stay in the store. A restore into
another project makes a bucket there that serves those files through an
alias. This document says which buckets an alias may name, where the rule
is applied, and what a person sees when a restore is refused.

## The rule

A bucket may serve the files of another bucket only when that bucket:

- exists, and is not being deleted;
- was made by a project for its app: never the platform's own, nor a
  database's backups;
- is in a project of the same workspace: the workspace recorded when the
  platform made each project (shpyrd-spec-008) and the one each namespace
  is labelled with now must both be the same. A project without the record
  is in no other project's workspace.

One function, `bucketscope.Source`, finds the bucket and applies the rule.
The API and the controller both call it. What an archive says of a bucket
is only the name to look for.

A bucket that serves another's files has none of its own. An export of its
project names the bucket the files are in, and a restore of an older export
finds it; both buckets are judged. The controller refuses an alias to a
bucket that has one.

The person restoring must also be able to administer the project that holds
the bucket: the action an export of it asks for.

No alias is needed, and nothing is judged, when the archive carries the
files, when it names the restored project's own bucket, and when the
project still has a bucket of that name, which is kept as it is. A bucket
of that name that is the platform's refuses the restore.

## What the API answers

The buckets are judged before the project is paused.

| Case | Answer |
| ---- | ------ |
| A bucket outside the rule, or that the person does not administer | 409; the project is not paused and nothing is created |
| The buckets cannot be read | 502; the same |

The 409 is the same sentence in every case, so it does not say whether the
bucket exists. It says to restore an archive exported with files, or to
create an empty bucket of that name first and restore without them. The
reason is in the server's log, and the refusal is in the audit log as
`project.restore.refused`.

The step that writes the alias refuses one that was not judged.

## What the controller does

The controller applies the rule, without the person's role, to a bucket
with an alias before the store is asked for it. Outside the
rule, the store is asked for nothing, no credential is written, and the
bucket's phase is `Failed`.

A served bucket's alias is settled: the store refuses a change of it. The
files stay the first bucket's: when that one is deleted with its contents,
the bucket that served them is empty.

## A project that was deleted

Its buckets went with it, so an archive exported without files does not
restore them into another project: the restore is refused, so that nobody
gets the project back without its files unawares. The person may choose
it: with an empty bucket of the same name created in the new project, the
restore keeps that bucket and brings back the rest. Export with files
before deleting a project.
