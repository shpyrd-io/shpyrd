---
id: shpyrd-spec-007
type: spec
title: What a connection of an assistant may reach
status: active
date: 2026-12-01
related: [shpyrd-dec-004]
governs: [ee/mcp, pkg/api/host.go, pkg/api/tokens.go]
---

## Why

A person connects an assistant to a workspace through OAuth: the assistant
registers as a client, the person consents, and the assistant receives an
access token and a refresh token. That pair is a connection. This document
says where the access token is accepted, who may create personal tokens,
how many clients a workspace keeps, what the consent page shows, and when
cutting a connection takes effect. The choice behind the first rule is
shpyrd-dec-004.

## Where an access token is accepted

- An access token of a connection is accepted at the workspace's MCP
  endpoint, `/mcp`, and nowhere else.
- `/mcp` accepts it only when all of these hold: it is signed by the
  platform and not expired, its audience is this workspace's MCP address,
  it belongs to this workspace, its person may still act, and the
  connection it was issued for is live (below). Any other access token is
  answered 401 with a `WWW-Authenticate: Bearer` challenge, so that a
  client refreshes or authorizes again.
- A request to a route under `/api` that carries an access token, in
  `Authorization` or in `X-Shpyrd-Token`, is answered 403 with a message
  that the token is for the MCP endpoint. The handler does not run, and the
  request does not count as a failed attempt at the admin token.
- Without a license in force the OAuth and MCP routes answer 402 and the
  API answers an access token as it answers any unknown bearer.
- A personal API token is unchanged: it works on `/api` and on `/mcp`.

## How the tools read the workspace

The tools of the MCP endpoint read through the API in the same process
(`Host.ServeAPI`). The call carries the caller that `/mcp` already
identified, with its roles, in the request's context under a key private to
`pkg/api`. It forwards no bearer. Nothing a client sends, a header, a query
parameter or a cookie, produces that value, so the path is reachable only
from inside the server. It sets nothing when the request has no identity.

A connection with the read scope sees a project as a viewer, whatever the
person's own role.

## Who may create personal tokens

`POST /api/tokens` creates a token only for:

- a dashboard session;
- the credential of a CLI sign-in;
- the admin token.

Every other identity is refused with 403: a personal API token, and any
identity made by an extension's identifier. The rule names who may, not who
may not, so a new kind of identity creates no token until it is added here.

## Registered clients

- A workspace keeps at most 1000 registered clients.
- A registration that arrives at the limit first removes clients of that
  workspace that never led to a connection and were registered more than 24
  hours ago, the oldest first and only as many as it needs. Then it
  succeeds.
- A client that has, or ever had, a connection is not removed, and neither
  is one with an authorization code waiting to be exchanged.
- When nothing can be removed, the registration is answered 429 with an
  OAuth error body and nothing is stored.
- The limit is per workspace: one workspace at its limit changes nothing at
  another.
- The count, the removal and the insert happen as one step, also with
  several replicas of the server.

A client removed this way registers again.

## The consent page

The page shows the name the client gave itself, the host its answer goes
to, the workspace, the person's account and what is asked. It draws the
initial of the name. It draws no brand mark: the name is the client's own
claim.

## Cutting a connection

- An access token carries the id of its connection. That id stays the same
  when the refresh token rotates.
- `/mcp` looks the connection up on every request. When it is gone or
  expired, or it belongs to another client or person, the answer is 401
  with the challenge.
- So a connection cut from the dashboard, or revoked by the client at
  `/oauth/revoke`, stops at the next request.
- A refresh rotates the refresh token; the previous one is refused. A
  narrower scope may be asked at a refresh, never a wider one.

An access token issued before connections carried an id names none, and is
refused once; the client's refresh token still works.

## What remains

- A narrower scope asked at a refresh narrows that access token only; the
  next refresh may return to the connection's scope.
- The `projects:write` scope is still offered and grants nothing through
  the tools, which only read.
- The lifetime of a connection as a whole is not set by this document.
