// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	"go.mondoo.com/ranger-rpc/plugins/authentication/statictoken"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"go.mondoo.com/ranger-rpc/status"
	"go.opentelemetry.io/otel"
)

// The code of docs/migrating-to-connect.md. Keep the two in step.
func Example() {
	impl := service{}
	mux := http.NewServeMux()

	// Server.
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, impl)

	observe, err := rangerconnect.NewOtelObserver(otel.Meter("api"))
	if err != nil {
		panic(err)
	}

	var engine rangerconnect.Toggle
	h, err := rangerconnect.NewHandler(srv,
		rangerconnect.WithLegacy(compatpb.NewCompatServiceServer(impl), engine.Select),
		rangerconnect.WithObserver(observe),
	)
	if err != nil {
		panic(err)
	}
	mux.Handle("/CompatService/", h)
	mux.Handle("/"+compatpbconnect.CompatServiceName+"/", h)

	ts := httptest.NewServer(mux)
	defer ts.Close()
	ctx := context.Background()
	httpClient, token := ts.Client(), statictoken.NewRangerPlugin("token")

	// Clients in the field, on both engines.
	old, err := compatpb.NewCompatServiceClient(ts.URL, httpClient, token)
	if err != nil {
		panic(err)
	}
	for _, e := range []rangerconnect.Engine{rangerconnect.EngineRanger, rangerconnect.EngineConnect} {
		engine.Set(e)
		_, err = old.Fail(ctx, &compatpb.FailRequest{Code: int32(codes.NotFound), Message: "gone"})
		fmt.Println("ranger client,", e, "engine:", status.Code(err))
	}

	// Migrated client.
	client := compatpbconnect.NewCompatServiceClient(connect.NewClient(
		connecthttp.NewTransport(
			rangerconnect.PluginHTTPClient(httpClient, token),
			ts.URL,
			connecthttp.WithReadMaxBytes(0),
		),
	))
	_, err = client.Fail(ctx, &compatpb.FailRequest{Code: int32(codes.NotFound), Message: "gone"})
	fmt.Println("Connect client:", connect.CodeOf(err), status.Code(rangerconnect.FromConnectError(err)))

	// Migrated client, against a server that only speaks ranger.
	client = compatpbconnect.NewCompatServiceClient(connect.NewClient(
		connecthttp.NewTransport(
			rangerconnect.RangerWire(rangerconnect.PluginHTTPClient(httpClient, token)),
			ts.URL,
			connecthttp.WithReadMaxBytes(0),
		),
	))
	_, err = client.Fail(ctx, &compatpb.FailRequest{Code: int32(codes.NotFound), Message: "gone"})
	fmt.Println("Connect client over RangerWire:", connect.CodeOf(err))

	// Output:
	// ranger client, ranger engine: NotFound
	// ranger client, connect engine: NotFound
	// Connect client: not_found NotFound
	// Connect client over RangerWire: not_found
}
