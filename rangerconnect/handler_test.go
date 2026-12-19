// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect_test

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect/v2"
	"go.mondoo.com/ranger-rpc/rangerconnect"
)

func noop(context.Context, connect.Spec, connect.ServerStream) error { return nil }

func unary(procedure string) connect.Method {
	return connect.Method{
		Spec:    connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: procedure},
		Handler: noop,
	}
}

// Two services with the same bare name in different packages (acme.v1.Webhook
// and other.v1.Webhook) cannot share a ranger path, so they cannot share a
// handler.
func TestNewHandlerRejectsSharedRangerPath(t *testing.T) {
	srv := rangerconnect.NewServer()
	srv.Register(unary("/acme.v1.Webhook/Send"), unary("/other.v1.Webhook/Send"))
	if _, err := rangerconnect.NewHandler(srv); err == nil {
		t.Fatal("NewHandler accepted two services at /Webhook/")
	}
}

func TestNewHandlerAcceptsDistinctServices(t *testing.T) {
	srv := rangerconnect.NewServer()
	srv.Register(unary("/acme.v1.Webhook/Send"), unary("/acme.v1.Scan/Run"))
	if _, err := rangerconnect.NewHandler(srv); err != nil {
		t.Fatal(err)
	}
}

func TestErrorConversionRoundTrip(t *testing.T) {
	ce := connect.NewError(connect.CodeFailedPrecondition, "nope")
	back := rangerconnect.ToConnectError(rangerconnect.FromConnectError(ce))
	var got *connect.Error
	if !errors.As(back, &got) || got.Code() != connect.CodeFailedPrecondition || got.Message() != "nope" {
		t.Fatalf("got %v", back)
	}
}

func TestToggle(t *testing.T) {
	var tg rangerconnect.Toggle
	if tg.Engine() != rangerconnect.EngineRanger {
		t.Fatal("zero Toggle must select the ranger engine")
	}
	tg.Set(rangerconnect.EngineConnect)
	if tg.Select(nil) != rangerconnect.EngineConnect {
		t.Fatal("Toggle did not switch to connect")
	}
}

func TestPercentage(t *testing.T) {
	for _, tc := range []struct {
		percent int
		want    rangerconnect.Engine
	}{{0, rangerconnect.EngineRanger}, {100, rangerconnect.EngineConnect}} {
		sel := rangerconnect.Percentage(func() int { return tc.percent })
		for range 100 {
			if got := sel(nil); got != tc.want {
				t.Fatalf("Percentage(%d) selected %s", tc.percent, got)
			}
		}
	}
	sel := rangerconnect.Percentage(func() int { return 50 })
	seen := map[rangerconnect.Engine]int{}
	for range 1000 {
		seen[sel(nil)]++
	}
	if seen[rangerconnect.EngineRanger] < 350 || seen[rangerconnect.EngineConnect] < 350 {
		t.Fatalf("Percentage(50) split %v", seen)
	}
}
