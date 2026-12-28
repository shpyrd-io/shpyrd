---
id: shpyrd-spec-010
type: spec
title: What blocking an account ends
status: active
date: 2026-12-28
related: [shpyrd-spec-007]
governs: [pkg/store/account_blocks.go, pkg/api/account_blocks.go, internal/cli/accounts.go, apps/console/src/screens/accounts.tsx]
---

## Why

A workspace suspends a person for itself. The platform's operator also needs
to end a person's access everywhere at once, whatever workspaces they are
in, without stopping those workspaces for the people who share them.

## Whom a block is about

An account: the issuer, connector and subject the identity provider vouches
for. An email decides nothing, because it can change hands. Two accounts with
one email are two accounts, and so are two connectors with one subject.

## What a block does

- Every identity of the account reads as suspended, in every workspace and at
  the console, those made after the block included. Whatever asks for a
  person's status or roles therefore refuses it, with no rule of its own.
- The account's sessions, API tokens, CLI credentials, assistant connections
  and pending authorization codes are deleted in the same transaction.
- A sign-in is refused at every door, before anything is recorded.
- What stays open, a terminal or a followed log, asks every 10 seconds
  whether its person is still admitted, and ends when they are not. The
  answer may be 5 seconds old. This holds for a person a workspace suspends
  or removes too.
- An app behind the platform's sign-in refuses the next request within about
  25 seconds: the ingress keeps an answer for 20.
- A credential that outlives a session (an API token, a CLI sign-in, an
  assistant connection) is made only after asking the store whether the
  session is still open, so a session a block ended makes none.
- A server that did not make the block applies it when it next reads the
  workspace's people, within 5 seconds.
- When the database does not answer, a sign-in is refused, and what is
  already open waits for the next look.

It suspends no workspace, stops no process and removes no role. Projects the
person set up to deploy from a repository keep deploying from it.

## Who may block

The console's administrators, and an extension that hears of it from the
identity provider (`ext.Deps.BlockAccount`). An extension may lift a block
made by any extension, since a block does not record which one. A person's
block takes the place of an extension's, so that only a person lifts it: an
extension asking to lift a block a person made is answered as if there were no
block, and the block stays. Nobody blocks themself. A workspace's
administrators do not lift a block: letting the person back in answers 409. A
block needs a reason when a person makes it.

Before confirming, the operator sees the workspaces the account is in, and
which of them have no other owner. An account is found by any email it has
in any workspace, and shown with all its workspaces, by the email asked for.

## Unblocking

The person may sign in again, with the roles they had. Nothing the block
deleted comes back, and a session opened while the block was being made is
deleted too. A suspension a workspace made is its own and stays.

## Backup

The platform's backup lists the blocks (`cluster/account-blocks.json`), of no
workspace. A restore makes them again before anything else, with who had
made each one; an account blocked meanwhile keeps its block. One that cannot
be made again is a warning at the end, and the restore goes on.

A workspace's dump records a blocked person as suspended. Restored after
an unblock, it leaves them suspended there until an administrator lets them
back in.

## Audit

`account.block` and `account.unblock`, once each, with who did it, the
account and the reason. An unblock without a reason of its own records the
reason of the block it lifts. Blocking a blocked account records nothing and keeps
the first block, unless a person's takes the place of an extension's.
