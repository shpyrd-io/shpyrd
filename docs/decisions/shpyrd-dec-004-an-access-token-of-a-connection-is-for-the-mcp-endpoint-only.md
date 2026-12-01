---
id: shpyrd-dec-004
type: decision
title: An access token of a connection is for the MCP endpoint only
status: accepted
date: 2026-12-01
related: [shpyrd-spec-007]
governs: [ee/mcp, pkg/api/host.go, pkg/api/tokens.go]
---

## Context

- A connection of an assistant is made for one resource: the workspace's
  MCP endpoint. Its access token names that endpoint as its audience.
- The tools of the endpoint are few and only read. They read through the
  workspace API inside the server.
- The person consents, on the consent page, to what the tools do. A
  credential that reaches further than the page says is not what the person
  agreed to.
- A personal token is a different credential: a person makes it for
  themselves, for a script or a pipeline, and it lives until they remove
  it.

## Decision

An access token of a connection is accepted at `/mcp` and refused on every
route of `/api` (shpyrd-spec-007). The endpoint checks the token's audience
and that its connection is live.

The tools keep reading through the API by a call inside the server that
carries the caller `/mcp` already identified. It carries no bearer, and
nothing a client sends can stand in for it.

Creating a personal token is allowed by a positive rule: a dashboard
session, the credential of a CLI sign-in, or the admin token. No other
identity creates one.

## Alternatives considered

- **A list of API routes an access token may call** (the project routes,
  writes with the write scope). It keeps a connection able to act through
  the API, but every new route then needs a decision, and nothing the
  platform ships needs it: the tools go through `/mcp`.
- **A list of API routes an access token may not call.** A route added
  later would be open to it by default.
- **Leaving the API as it was and changing only who creates tokens.** The
  access token would stay valid outside the resource it names.
- **A list of identities that may not create tokens.** A new kind of
  identity would create tokens until someone remembered to add it.

## Consequences

- A client that sends its access token to `/api` gets 403. A client that
  uses `/mcp`, the documented flow, sees no change.
- The `projects:write` scope grants nothing until the endpoint has tools
  that write. Whether to keep offering it is a separate choice.
- A script that needs the API uses a personal token or `shpyrd login`, as
  the documentation of the endpoint now says.
- Whether these access tokens ever get a git audience is answered "not by
  default": a new audience is a new decision.
- An extension that adds a way to identify a caller gets no token creation
  with it.
