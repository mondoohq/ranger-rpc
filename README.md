# Ranger RPC

Ranger RPC is a simple and fast proto-based RPC framework

> [!IMPORTANT]
> **We are migrating from Ranger RPC to [Connect RPC](https://connectrpc.com).**
> Ranger RPC is in maintenance mode: new services should use Connect, and
> existing ones move over without changing their proto files. Clients already
> in the field keep working throughout. The decision and the plan are in
> [ADR 0001](docs/adr/0001-migrate-to-connect-rpc.md).

## Migrating to Connect RPC

**[The migration guide](docs/migrating-to-connect.md) shows the code changes**
for servers, clients and handlers. In short:

1. Generate Connect code from the same proto files, next to the ranger code.
2. Mount the service through [`rangerconnect`](rangerconnect). One handler
   answers ranger clients as before, and Connect, gRPC and gRPC-Web clients
   too. A runtime flag picks the engine, so it rolls out and back without a
   deploy.
3. Move clients to the generated Connect clients.
4. Rewrite handlers to Connect's errors and headers, and remove the ranger
   code.

Clients in the field need no change. [`compat/`](compat) tests that: it runs
[every kind of client against every kind of server](compat/MATRIX.md), and
compares raw responses of the ranger server and the bridge.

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
