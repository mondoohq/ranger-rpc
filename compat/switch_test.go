// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect/v2/connecthttp"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	"go.mondoo.com/ranger-rpc/rangerconnect"
)

type observations struct {
	mu   sync.Mutex
	list []rangerconnect.Observation
}

func (o *observations) observe(_ context.Context, obs rangerconnect.Observation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.list = append(o.list, obs)
}

func (o *observations) take() []rangerconnect.Observation {
	o.mu.Lock()
	defer o.mu.Unlock()
	l := o.list
	o.list = nil
	return l
}

// TestEngineSwitch flips the engine at run time, as a feature flag does,
// and checks that the observer sees each call on the engine that answered
// it, with the same HTTP status and code from both engines.
func TestEngineSwitch(t *testing.T) {
	var toggle rangerconnect.Toggle
	var seen observations

	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, service{})
	h, err := rangerconnect.NewHandler(srv,
		rangerconnect.WithLegacy(compatpb.NewCompatServiceServer(service{}), toggle.Select),
		rangerconnect.WithObserver(seen.observe))
	if err != nil {
		t.Fatal(err)
	}
	ts := startServer(t, h, false)
	env := clientEnv{baseURL: ts.URL + "/api", http: &recorder{next: ts.Client()}}
	rangerClient := clientKinds[0].build(env)
	connectClient := newConnectCaller(env, env.http)
	grpcClient := newConnectCaller(env, env.http, connecthttp.WithGRPC())
	grpcWebClient := newConnectCaller(env, env.http, connecthttp.WithGRPCWeb())
	ctx := context.Background()

	const procedure = "/rangercompat.v1.CompatService/Fail"
	for _, c := range append([]codes.Code{codes.OK}, allCodes...) {
		call := func(cl caller) {
			if c == codes.OK {
				_, _ = cl.Echo(ctx, &compatpb.EchoRequest{})
				return
			}
			_, _ = cl.Fail(ctx, &compatpb.FailRequest{Code: int32(c), Message: "x"})
		}

		byEngine := map[rangerconnect.Engine]rangerconnect.Observation{}
		for _, engine := range []rangerconnect.Engine{rangerconnect.EngineRanger, rangerconnect.EngineConnect} {
			toggle.Set(engine)
			call(rangerClient)
			obs := seen.take()
			if len(obs) != 1 {
				t.Fatalf("%s on %s: %d observations, want 1", c, engine, len(obs))
			}
			o := obs[0]
			if o.Engine != engine || o.Protocol != rangerconnect.ProtocolRanger || o.Code != c {
				t.Errorf("%s on %s: observed engine=%s protocol=%s code=%s", c, engine, o.Engine, o.Protocol, o.Code)
			}
			if c != codes.OK && o.Procedure != procedure {
				t.Errorf("%s on %s: procedure %q, want %q", c, engine, o.Procedure, procedure)
			}
			byEngine[engine] = o
		}
		if r, n := byEngine[rangerconnect.EngineRanger], byEngine[rangerconnect.EngineConnect]; r.HTTPStatus != n.HTTPStatus {
			t.Errorf("%s: HTTP %d from the ranger engine, %d from the connect engine", c, r.HTTPStatus, n.HTTPStatus)
		}

		// Connect-path calls ignore the flag: the ranger server cannot
		// answer them.
		toggle.Set(rangerconnect.EngineRanger)
		for _, tc := range []struct {
			client   caller
			protocol rangerconnect.Protocol
		}{{connectClient, rangerconnect.ProtocolConnect}, {grpcClient, rangerconnect.ProtocolGRPC}, {grpcWebClient, rangerconnect.ProtocolGRPCWeb}} {
			call(tc.client)
			obs := seen.take()
			if len(obs) != 1 {
				t.Fatalf("%s over %s: %d observations, want 1", c, tc.protocol, len(obs))
			}
			if o := obs[0]; o.Engine != rangerconnect.EngineConnect || o.Protocol != tc.protocol || o.Code != c {
				t.Errorf("%s over %s: observed engine=%s protocol=%s code=%s", c, tc.protocol, o.Engine, o.Protocol, o.Code)
			}
		}
	}
}

// Without WithLegacy, every call is the Connect engine's.
func TestNoLegacyMeansConnect(t *testing.T) {
	var seen observations
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, service{})
	h, err := rangerconnect.NewHandler(srv, rangerconnect.WithObserver(seen.observe))
	if err != nil {
		t.Fatal(err)
	}
	ts := startServer(t, h, false)
	env := clientEnv{baseURL: ts.URL + "/api", http: &recorder{next: ts.Client(), inject: http.Header{}}}
	if _, err := clientKinds[0].build(env).Nothing(context.Background(), &compatpb.Empty{}); err != nil {
		t.Fatal(err)
	}
	if obs := seen.take(); len(obs) != 1 || obs[0].Engine != rangerconnect.EngineConnect {
		t.Fatalf("observations %+v", obs)
	}
}
