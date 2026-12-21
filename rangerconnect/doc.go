// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

// Package rangerconnect lets services written for Connect RPC v2 keep
// serving the clients that speak ranger-rpc, and lets Connect clients talk to
// servers that only speak ranger-rpc. It is the bridge for moving from
// ranger-rpc to Connect without changing a proto file and without breaking a
// client already in the field.
//
// The two protocols are close: both are unary HTTP POSTs of a protobuf or
// JSON body. They differ in four places, and this package covers each:
//
//   - Path. ranger routes by the bare service name (/Scan/Run), Connect by
//     the fully-qualified one (/cnspec.v1.Scan/Run).
//   - Content type. ranger sends application/protobuf (and accepts
//     application/octet-stream, application/grpc+proto and no content type);
//     Connect expects application/proto.
//   - Errors. ranger answers a google.rpc.Status, encoded like the response,
//     with its own HTTP status mapping and a Retry-After header; Connect
//     answers a JSON object with a string code.
//   - JSON. ranger writes proto field names (big_number); Connect writes
//     lowerCamelCase (bigNumber). Both read either.
//
// Server side, NewHandler serves the services of a connect.Server on both
// protocols at once: Connect, gRPC and gRPC-Web at the Connect paths, and
// ranger at the ranger paths, behind the same HTTP middleware, rangerguard
// included. A handler written against ranger's generated
// interface is already a Connect v2 handler, since the method shapes match;
// NewServer adds the interceptor that turns the ranger status errors those
// handlers and their interceptors return into Connect errors.
//
// Client side, PluginHTTPClient runs ranger ClientPlugins (bearer tokens,
// request signing) under a Connect client, RangerWire makes a Connect client
// speak the ranger protocol to a server that has not moved yet, and
// FromConnectError turns a Connect error back into a ranger status error for
// callers that check status.Code.
package rangerconnect
