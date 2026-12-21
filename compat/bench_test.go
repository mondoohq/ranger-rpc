// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// benchServers are the ways a ranger call can be served: by the ranger
// server, by the switch on the ranger engine with metrics, by the bridge, and
// by the switch on the Connect engine with metrics.
func benchServers(b *testing.B) map[string]http.Handler {
	obs, err := rangerconnect.NewOtelObserver(noop.NewMeterProvider().Meter("x"))
	if err != nil {
		b.Fatal(err)
	}
	mk := func(opts ...rangerconnect.Option) http.Handler {
		srv := rangerconnect.NewServer()
		compatpbconnect.RegisterCompatServiceHandler(srv, service{})
		h, err := rangerconnect.NewHandler(srv, opts...)
		if err != nil {
			b.Fatal(err)
		}
		return h
	}
	legacy := compatpb.NewCompatServiceServer(service{})
	return map[string]http.Handler{
		"1-ranger":             legacy,
		"2-switch-ranger+obs":  mk(rangerconnect.WithLegacy(legacy, rangerconnect.Fixed(rangerconnect.EngineRanger)), rangerconnect.WithObserver(obs)),
		"3-bridge":             mk(),
		"4-switch-connect+obs": mk(rangerconnect.WithLegacy(legacy, rangerconnect.Fixed(rangerconnect.EngineConnect)), rangerconnect.WithObserver(obs)),
	}
}

func benchReq(pad int) *compatpb.EchoRequest {
	return &compatpb.EchoRequest{
		Text: "hello", BigNumber: 1 << 40, Blob: []byte("blob"), Tags: []string{"a", "b", "c"},
		Children:  map[string]*compatpb.Inner{"x": {Name: "x", Value: 1}, "y": {Name: "y", Value: 2}},
		Inner:     &compatpb.Inner{Name: "in", Value: 3},
		Choice:    &compatpb.EchoRequest_ChoiceText{ChoiceText: "c"},
		CreatedAt: timestamppb.Now(), Padding: bytes.Repeat([]byte{'p'}, pad),
		EchoHeaders: []string{"Authorization"},
	}
}

// BenchmarkServe measures a ranger call on the server, without the network,
// for each server of benchServers, in protobuf and JSON, small, 64 KiB and
// 4 MiB, and for an error. Compare the servers with benchstat:
//
//	go test -run '^$' -bench Serve -count 10 . | tee new.txt
func BenchmarkServe(b *testing.B) {
	type body struct {
		name, ct string
		data     []byte
		path     string
	}
	var bodies []body
	for _, pad := range []int{0, 64 << 10, 4 << 20} {
		m := benchReq(pad)
		pb, _ := proto.Marshal(m)
		js, _ := protojson.Marshal(m)
		suffix := map[int]string{0: "small", 64 << 10: "64KiB", 4 << 20: "4MiB"}[pad]
		bodies = append(bodies,
			body{"proto-" + suffix, "application/protobuf", pb, "/CompatService/Echo"},
			body{"json-" + suffix, "application/json", js, "/CompatService/Echo"})
	}
	failJS := []byte(`{"code":5,"message":"nope","retry_after_ms":1500}`)
	bodies = append(bodies, body{"json-error", "application/json", failJS, "/CompatService/Fail"})

	servers := benchServers(b)
	for _, bd := range bodies {
		for _, name := range []string{"1-ranger", "2-switch-ranger+obs", "3-bridge", "4-switch-connect+obs"} {
			h := servers[name]
			b.Run(bd.name+"/"+name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(bd.data)))
				for b.Loop() {
					req := httptest.NewRequest(http.MethodPost, bd.path, bytes.NewReader(bd.data))
					req.Header.Set("Content-Type", bd.ct)
					req.Header.Set("Authorization", "Bearer abc")
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != 200 && !strings.Contains(bd.name, "error") {
						b.Fatalf("%d %s", rec.Code, rec.Body.String())
					}
				}
			})
		}
	}
}
