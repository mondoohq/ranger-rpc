# ADR 0001: Migrate from ranger-rpc to Connect RPC

- Status: Proposed
- Date: 2026-12-19

## Context

ranger-rpc is a small RPC framework of our own: unary protobuf or JSON over
HTTP POST, with generated clients and servers (`protoc-gen-rangerrpc`), an
OpenAPI generator, and the rangerguard authentication middleware. cnspec and
mql call Mondoo's API through ranger-rpc clients, and `cnspec serve api`
runs a ranger-rpc server.

[Connect RPC](https://connectrpc.com) covers the same ground and more: it
serves the Connect, gRPC and gRPC-Web protocols from one handler, has
clients for Go, TypeScript, Swift and Kotlin, supports streaming, and is
maintained by a wider community. New services already use Connect v2. Keeping
two RPC stacks costs maintenance, and ranger-rpc lacks features we now need,
such as deadline propagation and streaming.

What makes the move hard is that ranger-rpc clients are already shipped in
cnspec and mql binaries that we cannot update. Servers must keep answering
them, unchanged, for as long as those versions are supported.

The two protocols are close. Both send a unary HTTP POST with a protobuf or
JSON body, and a Connect v2 handler interface has the same Go method shape as
ranger-rpc's generated service interface. They differ on the wire in a few
places:

| Aspect | ranger-rpc | Connect v2 |
| --- | --- | --- |
| Path | `/<Service>/<Method>` | `/<package>.<Service>/<Method>` |
| Content type | `application/protobuf` | `application/proto` |
| Error body | `google.rpc.Status` in the response's encoding | JSON with a string code |
| HTTP status of an error | ranger-rpc's table | Connect's table |
| `Retry-After` | Set from `RetryInfo` | Not set |
| JSON field names | Proto names (`big_number`) | lowerCamelCase (`bigNumber`) |
| Errors a handler returns | ranger-rpc `status` errors | Other errors become `Unknown` with no message |
| Request headers in a handler | `metadata.FromIncomingContext` | `connect.CallInfoForServerContext` |
| Message size limit | None | 4 MiB by default |

The compatibility matrix in [`compat/`](../../compat) runs every scenario
for every kind of client against every kind of server; see
[`compat/MATRIX.md`](../../compat/MATRIX.md). Mounting today's handlers on a
stock Connect handler fails every ranger-rpc client, and loses 15 of 16 error
codes for Connect clients.

## Decision

We migrate to Connect RPC v2, keeping every proto file as it is.

1. **Servers move first, behind a bridge.** The `rangerconnect` package
   serves the services of a `connect.Server` on both protocols from one
   `http.Handler`: Connect, gRPC and gRPC-Web at the Connect paths, and
   ranger-rpc at the ranger paths. On the ranger paths it reproduces
   ranger-rpc's wire format: content types, JSON names, error bodies, HTTP
   status codes and `Retry-After`. Handlers keep returning ranger-rpc
   `status` errors and reading ranger-rpc metadata until they are rewritten.
2. **The switch is a runtime flag, per call.** `rangerconnect.WithLegacy`
   keeps the ranger-rpc server behind the bridge, and an `EngineSelector`
   decides for each ranger-path call which engine answers it: a fixed
   choice, a `Toggle`, a `Percentage`, or any function of the request (per
   organization, per client version). Rolling back is a flag change, not a
   deploy.
3. **Every call is observed.** `rangerconnect.WithObserver` reports the
   engine, protocol, procedure, HTTP status, RPC code and duration of every
   call, read the same way for both engines. `NewOtelObserver` records them
   as OpenTelemetry metrics, so the two engines can be compared per method
   before the flag moves further.
4. **Clients move second.** cnspec and mql switch to Connect-generated
   clients. `rangerconnect.PluginHTTPClient` keeps the ranger-rpc client
   plugins (tokens, request signing), `FromConnectError` keeps
   `status.Code(err)` checks working, and `RangerWire` lets a Connect client
   call a server that only speaks ranger-rpc.
5. **ranger-rpc is retired last**, once no supported client calls a ranger
   path.

## Migration plan

[Migrating to Connect RPC](../migrating-to-connect.md) describes the code
changes for each phase.

| Phase | What changes | Gate to the next phase |
| --- | --- | --- |
| 0. Tooling | ranger-rpc requires Go 1.26 and ships `rangerconnect`; Connect code is generated next to ranger-rpc code from the same protos; the matrix runs in CI | Matrix passes in CI |
| 1. Servers behind the bridge | Each service is mounted through `rangerconnect.NewHandler` with `WithLegacy`, `WithoutConnectPaths` and the flag on `EngineRanger`; the flag then moves to `EngineConnect` by percentage or by organization | For each method, error rate, codes and latency of the connect engine match the ranger engine at 100% for a week |
| 2. Connect paths open | `WithoutConnectPaths` is dropped; authorization rules cover the Connect paths | Connect clients in production |
| 3. Handlers on Connect | Handlers return `connect.Error` and read `connect.CallInfo`; `WithoutRangerMetadata`; the legacy server is removed | No `WithLegacy` left |
| 4. Clients on Connect | cnspec and mql use Connect clients: native Connect against the API, `RangerWire` against ranger-only servers | Oldest supported release speaks Connect |
| 5. Retirement | Ranger paths and `protoc-gen-rangerrpc` are removed; ranger-rpc is archived | Ranger-path traffic is near zero |

## Consequences

- Shipped clients keep working without change: on a ranger path, the bridge
  passes every scenario the ranger-rpc server passes.
- Modules that import ranger-rpc must build with Go 1.26, which Connect v2
  requires.
- ranger-rpc depends on Connect v2 while the migration runs.
- The ranger paths keep having no message size limit, so that no client
  breaks. The Connect paths have Connect's default of 4 MiB. A service that
  sets a limit sets it for both.
- A service whose proto file declares no package has the same path in both
  protocols. The bridge tells its clients apart by content type, and takes
  JSON without a `Connect-Protocol-Version` header for ranger-rpc.
- Services that share a bare name in different packages cannot share a
  bridge, just as they could not share a ranger-rpc mux; they keep separate
  mounts.
- Until clients move, deadlines still do not reach handlers: ranger-rpc
  clients do not send them.
- A raw HTTP caller gets the same answer from both engines: `TestWireParity`
  compares them request by request. The deliberate differences: a body that
  does not parse now fails with HTTP 400 `InvalidArgument` instead of HTTP
  500 `Unknown`, and a `Request-Timeout` that has already expired fails with
  `DeadlineExceeded` before the handler runs.
- rangerguard and its modules work in front of either engine and on either
  path (`compat/guard_test.go`). A Connect path is a second URL for each
  method, so rules that decide by URL must learn it before the Connect paths
  open.
- The Connect paths refuse HTTP GET unless a server opts in: a GET carries
  its message in the URL, which rangerguard's certificate authenticator does
  not sign.

## Alternatives considered

- **Switch servers to Connect at once, without a bridge.** Every shipped
  client would fail. Rejected.
- **Put a translating proxy in front of the servers.** It would do the same
  translation outside the process, add a hop, and could not observe both
  engines on the same call path. Rejected.
- **Keep ranger-rpc and add features to it.** We would keep maintaining a
  protocol, generators and clients for one company, with no clients for other
  languages. Rejected.
