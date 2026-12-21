# Migrating to Connect RPC

How to move a service and its clients from ranger-rpc to
[Connect RPC](https://connectrpc.com) v2. The reasons and the overall plan are
in [ADR 0001](adr/0001-migrate-to-connect-rpc.md).

- **Proto files do not change.**
- **Clients in the field do not change.** They keep calling the same URLs and
  get the same answers. See [What clients see](#what-clients-see).
- **Updating ranger-rpc alone changes nothing** but the Go version: it needs
  Go 1.26. Generated ranger code, servers and clients work as before until you
  take the steps below.

| Step | Who | Can be undone by |
| --- | --- | --- |
| [1. Generate Connect code](#1-generate-connect-code) | every service | deleting it |
| [2. Mount the service through the bridge](#2-mount-the-service-through-the-bridge) | servers | a deploy |
| [3. Move traffic to the Connect engine](#3-move-traffic-to-the-connect-engine) | servers | a flag |
| [4. Move clients](#4-move-clients) | Go clients | a release |
| [5. Move handlers](#5-move-handlers) | servers | a deploy |
| [6. Remove ranger](#6-remove-ranger) | servers, last | a deploy |

Servers go first: a migrated client needs a server that has passed step 3, or
[`RangerWire`](#a-server-that-only-speaks-ranger).

The examples use a service `Scan` in the proto package `acme.v1`, with
`option go_package = "example.com/acme/scan"`.

## 1. Generate Connect code

Install the plugin and add it next to the ranger one:

```sh
go install connectrpc.com/connect/v2/cmd/protoc-gen-connect-go@latest
```

```diff
-//go:generate protoc --go_out=. --go_opt=paths=source_relative --rangerrpc_out=. scan.proto
+//go:generate protoc --go_out=. --go_opt=paths=source_relative --rangerrpc_out=. --connect-go_out=. --connect-go_opt=paths=source_relative scan.proto
```

This adds a package `scanconnect` in a subdirectory. Keep the ranger code for
now; the two do not conflict.

## 2. Mount the service through the bridge

The implementation stays as it is. Connect's generated handler interface has
the same methods as ranger's, and the bridge keeps `status` errors and
`metadata.FromIncomingContext` working.

Before:

```go
mux.Handle("/Scan/", scan.NewScanServer(impl))
```

After:

```go
srv := rangerconnect.NewServer()
scanconnect.RegisterScanHandler(srv, impl)

observe, err := rangerconnect.NewOtelObserver(otel.Meter("api"))
if err != nil {
	return err
}

var engine rangerconnect.Toggle // starts on the ranger engine
h, err := rangerconnect.NewHandler(srv,
	rangerconnect.WithLegacy(scan.NewScanServer(impl), engine.Select),
	rangerconnect.WithObserver(observe),
	rangerconnect.WithoutConnectPaths(), // see below
)
if err != nil {
	return err
}
mux.Handle("/Scan/", h)
```

Check these points:

- **Use `rangerconnect.NewServer`**, not `connect.NewServer`. It converts
  `status` errors; without it, clients get `Unknown` for every error.
- **Keep the middleware.** Mount `h` where the ranger server was: behind the
  same rangerguard, CORS and `http.StripPrefix`.
- **Several services can share one `srv` and one `h`.** Pass a mux with their
  ranger servers to `WithLegacy`. Services with the same bare name, such as
  `acme.v1.Webhook` and `other.v1.Webhook`, need a handler each; `NewHandler`
  returns an error otherwise.
- **`With…UnknownFields…Server` options need no counterpart.** Unknown fields
  are accepted.
- **ranger's server span is not created by the Connect engine.** If a
  dashboard or alert reads `ranger.server.ServeHTTP`, move it to the metrics
  of `NewOtelObserver`, or instrument the HTTP server.

### rangerguard

rangerguard, its authenticators (certificate, static token, default user),
authorizers and hooks, and the ranger client plugins work as before, in front
of either engine and on either path: rangerguard sees an ordinary HTTP
request. [`compat/guard_test.go`](../compat/guard_test.go) checks each of them
with every client.

### Opening the Connect paths

Connect clients call `/acme.v1.Scan/Run` instead of `/Scan/Run`. These are new
public URLs. `WithoutConnectPaths` keeps them closed until everything that
decides by path knows them: authorization rules, the load balancer, rate
limits. An allow-list of ranger paths denies the new ones; a deny-list of
ranger paths does not stop them. An authorizer that needs the method
whichever path was called can decide in a Connect interceptor, by
`spec.Procedure`, which is always `/acme.v1.Scan/Run`. Then remove the option
and add the mount:

```diff
-	rangerconnect.WithoutConnectPaths(), // see below
 )
 ...
 mux.Handle("/Scan/", h)
+mux.Handle("/acme.v1.Scan/", h)
```

The Connect paths refuse messages over 4 MiB, Connect's default. The ranger
paths have no limit, as before, so one large request can take a lot of
memory: plan to set one, above the largest message your clients send. It then
applies to both, and a larger message fails with HTTP 429
`ResourceExhausted`:

```go
rangerconnect.WithHTTPOptions(connecthttp.WithReadMaxBytes(64<<20)),
```

Do not set it to 0: on the Connect paths, it also bounds what a gzip body may
unpack to. rangerguard's certificate authenticator reads the whole body
before any of this; `http.MaxBytesHandler` in front of rangerguard limits
that too, and ranger clients get the answer they got from ranger for it.

The Connect paths answer HTTP GET with 405. Connect allows GET for methods
marked `idempotency_level = NO_SIDE_EFFECTS`, with the message in the URL;
rangerguard's certificate authenticator signs the body, so a token signed for
an empty body would let any message through. `rangerconnect.WithConnectGET()`
allows GET, for services that do not depend on that signature.

## 3. Move traffic to the Connect engine

After the deploy, the ranger server still answers every ranger call. Connect
the flag to `engine`:

```go
engine.Set(rangerconnect.EngineConnect) // Set(rangerconnect.EngineRanger) rolls back
```

Or roll it out to a share of the calls, with a function that reads your flag:

```go
rangerconnect.WithLegacy(scan.NewScanServer(impl), rangerconnect.Percentage(func() int {
	return flags.Int("connect-engine-percent")
})),
```

Any `func(*http.Request) rangerconnect.Engine` works, to decide by
organization or client version.

Compare `ranger.engine=ranger` with `ranger.engine=connect` in
`ranger.server.calls` and `ranger.server.duration`, per `rpc.method` and
`rpc.code`. They should match, except that a request body that does not parse
counts as `InvalidArgument` instead of `Unknown`. At 100% without a
difference, the step is done.

## 4. Move clients

Before:

```go
client, err := scan.NewScanClient("https://api.example.com", httpClient, plugins...)
```

After:

```go
client := scanconnect.NewScanClient(connect.NewClient(
	connecthttp.NewTransport(
		rangerconnect.PluginHTTPClient(httpClient, plugins...),
		"https://api.example.com",
		connecthttp.WithReadMaxBytes(0), // ranger clients have no limit; Connect's default is 4 MiB
	),
))
```

`PluginHTTPClient` runs the ranger plugins, request signing included. The
methods have the same signatures. What they do differs in these places:

| | ranger client | Connect client | What to do |
| --- | --- | --- | --- |
| Error type | `status` error | `*connect.Error` | Use `connect.CodeOf(err)`, or keep `status.Code(err)` by converting first: `err = rangerconnect.FromConnectError(err)`. **Unconverted, `status.Code(err)` is always `Unknown`.** |
| Response on error | empty message | `nil` | Check `err` before using the response |
| Calling a method the server lacks | `NotFound` | `Unimplemented` | Check for both where the client falls back |
| Canceled or timed out | `Unknown` | `Canceled`, `DeadlineExceeded` | `errors.Is(err, context.Canceled)` works with both |
| Context deadline | stays in the client | sent to the server | The server now stops at the deadline |
| Handler returns a plain Go error | its text | no text | Return a `status` or `connect` error with a message for the client |

### A handler that calls another service

Connect does not forward another server's error: a handler that returns the
error of a Connect client as it is answers `Internal`, without a message.
ranger forwarded the code. Convert the error to keep that:

```go
resp, err := assets.Get(ctx, req)
if err != nil {
	return nil, rangerconnect.FromConnectError(err)
}
```

### A server that only speaks ranger

For a server that has not opened its Connect paths, such as an older on-premise
installation, wrap the HTTP client once more:

```go
rangerconnect.RangerWire(rangerconnect.PluginHTTPClient(httpClient, plugins...))
```

The client then calls `/Scan/Run` in ranger's format. This works with every
ranger server, migrated or not, so it is also a safe first release: move to
Connect code with `RangerWire`, and remove it when the servers are ready.

### Clients that are not in Go

JSON callers can stay on `/Scan/Run` until step 6. On the Connect paths, JSON
has other field names in responses (`bigNumber`, not `big_number`) and another
error body (`{"code":"not_found","message":"…"}`).

## 5. Move handlers

Optional while the bridge is in place, and needed for step 6. It can be done
method by method: both styles work side by side.

| ranger | Connect |
| --- | --- |
| `status.Error(codes.NotFound, "gone")` | `connect.NewError(connect.CodeNotFound, "gone")` |
| `status.Errorf(codes.NotFound, "no %s", id)` | `connect.Errorf(connect.CodeNotFound, "no %s", id)` |
| `st.WithDetails(msg)` | `d, err := connectproto.NewErrorDetail(msg)`, then `connectErr.WithDetail(d)` |
| `md, _ := metadata.FromIncomingContext(ctx)`<br>`md.First("X-Custom")` | `info, _ := connect.CallInfoForServerContext(ctx)`<br>`info.RequestHeader().Get("X-Custom")` |
| `md.First("X-Forwarded-For")`, which ranger extends with the client's address | `info.PeerAddr`, and `info.RequestHeader().Get("X-Forwarded-For")` for what the client sent |
| `md.First("X-Forwarded-Host")`, which ranger sets from the request | `info.RequestHeader().Get("Host")` |

On a ranger path, `info.RequestHeader()` holds the headers as the client sent
them, `Content-Type` and `Accept` included, as ranger metadata does. That
needs `rangerconnect.NewServer`, or `StatusInterceptor` outermost.

`rangerguard.UserFromContext(ctx)` works in both. rangerguard is HTTP
middleware and does not depend on ranger's server.

Start this only once step 3 is done for good: the ranger engine does not
understand Connect errors and would answer them with `Unknown`. Remove
`WithLegacy` first. When no handler reads ranger metadata, add
`rangerconnect.WithoutRangerMetadata()`. A ranger client's `Request-Timeout`
still sets the deadline.

## 6. Remove ranger

When `ranger.protocol=ranger` in `ranger.server.calls` is down to clients you
no longer support:

```go
srv := connect.NewServer()
scanconnect.RegisterScanHandler(srv, impl)
connecthttp.Mount(mux, srv)
```

**This is the step that breaks ranger clients.** It removes `/Scan/Run`. Then
delete the generated `*.ranger.go` files and the plugin from `go:generate`.

## What clients see

Until step 6, a ranger client cannot tell which engine answers. Both give the
same HTTP status, content type, `Retry-After` header and body, for every
combination of `Content-Type` and `Accept`, every error code and detail, plain
Go errors, missing methods and malformed paths, any HTTP method, any message
size, and a body limit set in front of the server.

[`compat/parity_test.go`](../compat/parity_test.go) sends the same raw
requests to both and compares the answers, and
[`compat/MATRIX.md`](../compat/MATRIX.md) does it with the generated clients.
Both run in CI.

There are two deliberate differences. Both calls fail either way:

- A request body that does not parse fails with HTTP 400 `InvalidArgument`
  instead of HTTP 500 `Unknown`. HTTP clients that retry 5xx answers no
  longer retry it.
- A `Request-Timeout` that has already expired, such as `1n` or a negative
  one, fails with `DeadlineExceeded` before the handler runs. ranger ran the
  handler with an expired context. ranger's Go client sends no
  `Request-Timeout`.
