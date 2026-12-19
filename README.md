# Ranger RPC

Ranger RPC is a simple and fast proto-based RPC framework

> [!IMPORTANT]
> **We are migrating from Ranger RPC to [Connect RPC](https://connectrpc.com).**
> Ranger RPC is in maintenance mode: new services should use Connect, and
> existing ones move over without changing their proto files. Clients already
> in the field keep working throughout. The decision and the plan are in
> [ADR 0001](docs/adr/0001-migrate-to-connect-rpc.md).

## Migrating to Connect RPC

The [`rangerconnect`](rangerconnect) package serves a Connect v2 service to
ranger clients and Connect, gRPC and gRPC-Web clients from one handler.
Mount it where the ranger server was mounted, behind the same middleware:

```go
srv := rangerconnect.NewServer() // turns ranger status errors into Connect errors
scanconnect.RegisterScanHandler(srv, impl)

var engine rangerconnect.Toggle // starts on the ranger engine
observe, err := rangerconnect.NewOtelObserver(otel.Meter("api"))
if err != nil {
	return err
}

h, err := rangerconnect.NewHandler(srv,
	// keep the ranger server and pick the engine per call, from a feature flag
	rangerconnect.WithLegacy(scan.NewScanServer(impl), engine.Select),
	// count calls by engine, protocol, method and code
	rangerconnect.WithObserver(observe),
	// Connect allows 4 MiB by default; ranger had no limit
	rangerconnect.WithHTTPOptions(connecthttp.WithReadMaxBytes(32<<20)),
)
if err != nil {
	return err
}
mux.Handle("/Scan/", h)                   // ranger clients
mux.Handle("/cnspec.v1.Scan/", h)         // Connect, gRPC and gRPC-Web clients

engine.Set(rangerconnect.EngineConnect)   // roll forward; Set(EngineRanger) rolls back
```

`rangerconnect.Percentage` rolls the Connect engine out to a share of calls,
and any `func(*http.Request) rangerconnect.Engine` can decide per user or
organization. On the client side, `PluginHTTPClient` runs ranger client
plugins under a Connect client, `FromConnectError` keeps `status.Code(err)`
working, and `RangerWire` lets a Connect client call a server that only speaks
ranger.

[`compat/MATRIX.md`](compat/MATRIX.md) shows what works for each kind of
client against each kind of server. `make test/compat` runs it.

## Design Goals

- simple & fast to use
- work with standard Protocol Buffers service definitions
- works with GO's standard http server and hence does not require HTTP 2
- minimal runtime dependencies
- make it easy to generate json/yaml/protobuf based APIs

## References

- [Protocol Buffers](https://developers.google.com/protocol-buffers)
- [GRPC Service Definition](https://grpc.io/docs/what-is-grpc/core-concepts/#service-definition)

## Kudos

This implementation is inspired by:

- [Rob Pike's video](https://www.youtube.com/watch?v=ENLWEfi0Tkg)
- [GRPC](https://grpc.io/)
- [Twirp](https://github.com/twitchtv/twirp).

We at Mondoo are huge NASA fans and we want to dedicate the name to the NASA [Ranger missions](https://science.nasa.gov/missions/ranger/) whose objective was to obtain the first close-up images of the surface of the Moon. These missions, which were the first American spacecraft to land on the moon, helped lay the groundwork for the Apollo program.

## Authors

- Christoph Hartmann
- Dominik Richter
