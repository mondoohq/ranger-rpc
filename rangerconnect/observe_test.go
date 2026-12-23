// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"go.mondoo.com/ranger-rpc/status"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/types/known/emptypb"
)

// answer receives the request and sends one message, or fails with err.
func answer(err error) connect.ServerFunc {
	return func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		if rerr := stream.Receive(&emptypb.Empty{}); rerr != nil {
			return rerr
		}
		if err != nil {
			return err
		}
		return stream.Send(&emptypb.Empty{})
	}
}

// serve sends one request through a handler for methods and returns the
// response and what the observer saw.
func serve(t *testing.T, srv *connect.Server, path string, hdr map[string]string, body []byte) (*httptest.ResponseRecorder, rangerconnect.Observation) {
	t.Helper()
	var seen []rangerconnect.Observation
	h, err := rangerconnect.NewHandler(srv, rangerconnect.WithObserver(
		func(_ context.Context, o rangerconnect.Observation) { seen = append(seen, o) }))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if len(seen) != 1 {
		t.Fatalf("%d observations, want 1", len(seen))
	}
	return w, seen[0]
}

// frame is one uncompressed frame with an empty message.
func frame() []byte { return make([]byte, 5) }

// A Connect stream answers HTTP 200 and puts its error into the last frame.
func TestObserveConnectStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want codes.Code
	}{
		{"ok", nil, codes.OK},
		{"error", status.Error(codes.PermissionDenied, "no"), codes.PermissionDenied},
		{"large error", status.Error(codes.NotFound, strings.Repeat("x", 32<<10)), codes.NotFound},
	} {
		for _, encoding := range []string{"", "gzip"} {
			t.Run(tc.name+"/"+encoding, func(t *testing.T) {
				srv := rangerconnect.NewServer()
				srv.Register(connect.Method{
					Spec:    connect.Spec{StreamType: connect.StreamTypeServer, Procedure: "/acme.v1.Scan/Watch"},
					Handler: answer(tc.err),
				})
				w, o := serve(t, srv, "/acme.v1.Scan/Watch", map[string]string{
					"Content-Type":            "application/connect+proto",
					"Connect-Accept-Encoding": encoding,
				}, frame())
				if w.Code != http.StatusOK || o.HTTPStatus != http.StatusOK {
					t.Fatalf("HTTP %d, observed %d", w.Code, o.HTTPStatus)
				}
				if got := w.Header().Get("Connect-Content-Encoding"); got != encoding {
					t.Fatalf("response encoding %q, want %q", got, encoding)
				}
				if o.Code != tc.want || o.Protocol != rangerconnect.ProtocolConnect {
					t.Errorf("observed %s over %s, want %s", o.Code, o.Protocol, tc.want)
				}
			})
		}
	}
}

func TestObserveGRPCWeb(t *testing.T) {
	for _, encoding := range []string{"", "gzip"} {
		for _, want := range []codes.Code{codes.OK, codes.ResourceExhausted} {
			t.Run(want.String()+"/"+encoding, func(t *testing.T) {
				var err error
				if want != codes.OK {
					err = status.Error(want, "x")
				}
				srv := rangerconnect.NewServer()
				m := unary("/acme.v1.Scan/Run")
				m.Handler = answer(err)
				srv.Register(m)
				_, o := serve(t, srv, "/acme.v1.Scan/Run", map[string]string{
					"Content-Type":         "application/grpc-web+proto",
					"Grpc-Accept-Encoding": encoding,
				}, frame())
				if o.Code != want || o.Protocol != rangerconnect.ProtocolGRPCWeb {
					t.Errorf("observed %s over %s, want %s", o.Code, o.Protocol, want)
				}
			})
		}
	}
}

// The method is the client's to choose, so an unregistered one must not
// reach the observer.
func TestObserveUnknownMethod(t *testing.T) {
	srv := rangerconnect.NewServer()
	srv.Register(unary("/acme.v1.Scan/Run"))
	for _, tc := range []struct{ path, contentType, want string }{
		{"/Scan/Run", "application/protobuf", "/acme.v1.Scan/Run"},
		{"/Scan/a8f3", "application/protobuf", "/acme.v1.Scan/unknown"},
		{"/acme.v1.Scan/Run", "application/proto", "/acme.v1.Scan/Run"},
		{"/acme.v1.Scan/a8f3", "application/proto", "/acme.v1.Scan/unknown"},
	} {
		_, o := serve(t, srv, tc.path, map[string]string{"Content-Type": tc.contentType}, nil)
		if o.Procedure != tc.want {
			t.Errorf("%s: observed procedure %q, want %q", tc.path, o.Procedure, tc.want)
		}
	}
}

// A service without a proto package has the same path for both kinds of
// client; the request's headers tell them apart.
func TestServiceWithoutPackage(t *testing.T) {
	grpcBody := frame()
	for _, tc := range []struct {
		name string
		hdr  map[string]string
		body []byte
		want rangerconnect.Protocol
	}{
		{"ranger proto", map[string]string{"Content-Type": "application/protobuf"}, nil, rangerconnect.ProtocolRanger},
		{"ranger json", map[string]string{"Content-Type": "application/json"}, []byte("{}"), rangerconnect.ProtocolRanger},
		{"ranger no content type", nil, []byte("{}"), rangerconnect.ProtocolRanger},
		{"ranger grpc+proto", map[string]string{"Content-Type": "application/grpc+proto"}, nil, rangerconnect.ProtocolRanger},
		{"connect proto", map[string]string{"Content-Type": "application/proto"}, nil, rangerconnect.ProtocolConnect},
		{"connect json", map[string]string{"Content-Type": "application/json", "Connect-Protocol-Version": "1"}, []byte("{}"), rangerconnect.ProtocolConnect},
		{"grpc", map[string]string{"Content-Type": "application/grpc", "Te": "trailers"}, grpcBody, rangerconnect.ProtocolGRPC},
		{"grpc+proto", map[string]string{"Content-Type": "application/grpc+proto", "Te": "trailers"}, grpcBody, rangerconnect.ProtocolGRPC},
		{"grpc-web", map[string]string{"Content-Type": "application/grpc-web+proto"}, grpcBody, rangerconnect.ProtocolGRPCWeb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := rangerconnect.NewServer()
			m := unary("/Scan/Run")
			m.Handler = answer(nil)
			srv.Register(m)
			w, o := serve(t, srv, "/Scan/Run", tc.hdr, tc.body)
			if o.Protocol != tc.want || o.Code != codes.OK || w.Code != http.StatusOK {
				t.Errorf("served over %s: HTTP %d, %s; want %s, OK", o.Protocol, w.Code, o.Code, tc.want)
			}
		})
	}
}

// An interceptor's ranger status error must reach the client like a
// handler's, and an interceptor may replace the handler's error.
func TestNewServerConvertsInterceptorErrors(t *testing.T) {
	deny := func(connect.ServerFunc) connect.ServerFunc {
		return func(context.Context, connect.Spec, connect.ServerStream) error {
			return status.Error(codes.Unauthenticated, "no token")
		}
	}
	for path, contentType := range map[string]string{
		"/Scan/Run":         "application/json",
		"/acme.v1.Scan/Run": "application/json",
	} {
		srv := rangerconnect.NewServer(deny)
		srv.Register(unary("/acme.v1.Scan/Run"))
		w, o := serve(t, srv, path, map[string]string{"Content-Type": contentType}, []byte("{}"))
		if w.Code != http.StatusUnauthorized || o.Code != codes.Unauthenticated || !strings.Contains(w.Body.String(), "no token") {
			t.Errorf("%s: HTTP %d, code %s, body %s", path, w.Code, o.Code, w.Body)
		}
	}

	var got error
	watch := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			got = next(ctx, spec, stream)
			return got
		}
	}
	srv := rangerconnect.NewServer(watch)
	m := unary("/acme.v1.Scan/Run")
	m.Handler = answer(status.Error(codes.NotFound, "gone"))
	srv.Register(m)
	serve(t, srv, "/Scan/Run", map[string]string{"Content-Type": "application/json"}, []byte("{}"))
	if connect.CodeOf(got) != connect.CodeNotFound {
		t.Errorf("interceptor saw %v, want a Connect NotFound", got)
	}
}

// bucketMeter keeps the boundaries a histogram is created with.
type bucketMeter struct {
	metricnoop.Meter
	bounds []float64
}

func (m *bucketMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	m.bounds = metric.NewFloat64HistogramConfig(opts...).ExplicitBucketBoundaries()
	return m.Meter.Float64Histogram(name, opts...)
}

// The duration is in seconds, so its buckets must separate milliseconds.
func TestOtelObserverBuckets(t *testing.T) {
	m := &bucketMeter{}
	if _, err := rangerconnect.NewOtelObserver(m); err != nil {
		t.Fatal(err)
	}
	fast, _ := slices.BinarySearch(m.bounds, 0.020)
	slow, _ := slices.BinarySearch(m.bounds, 0.400)
	if fast == slow {
		t.Errorf("20ms and 400ms share a bucket of %v", m.bounds)
	}
}

// vtMessage has vtprotobuf's marshaler.
type vtMessage struct{ *emptypb.Empty }

func (vtMessage) MarshalVT() ([]byte, error) { return []byte{0xa, 1, 0xff}, nil }

// ranger's server writes messages with vtprotobuf when they have it, which
// lets a string that is not valid UTF-8 through.
func TestRangerPathUsesVTProto(t *testing.T) {
	srv := rangerconnect.NewServer()
	m := unary("/acme.v1.Scan/Run")
	m.Handler = func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		if err := stream.Receive(&emptypb.Empty{}); err != nil {
			return err
		}
		return stream.Send(vtMessage{&emptypb.Empty{}})
	}
	srv.Register(m)
	w, _ := serve(t, srv, "/Scan/Run", map[string]string{"Content-Type": "application/protobuf"}, nil)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), []byte{0xa, 1, 0xff}) {
		t.Errorf("HTTP %d, body %x", w.Code, w.Body)
	}
}

// The text of an error that is not a status error reaches ranger clients, as
// it always did, and is withheld from Connect clients, as Connect does.
func TestPlainErrorText(t *testing.T) {
	for path, want := range map[string]bool{"/Scan/Run": true, "/acme.v1.Scan/Run": false} {
		srv := rangerconnect.NewServer()
		m := unary("/acme.v1.Scan/Run")
		m.Handler = answer(errors.New("db: no such asset"))
		srv.Register(m)
		w, o := serve(t, srv, path, map[string]string{"Content-Type": "application/json"}, []byte("{}"))
		if got := strings.Contains(w.Body.String(), "no such asset"); got != want || o.Code != codes.Unknown {
			t.Errorf("%s: code %s, body %s", path, o.Code, w.Body)
		}
	}
}

// A handler that returns the error of a call it made to another server.
func TestForwardedError(t *testing.T) {
	remote := connect.NewError(connect.CodeNotFound, "no such asset").WithRemote()
	for _, path := range []string{"/Scan/Run", "/acme.v1.Scan/Run"} {
		for _, tc := range []struct {
			name string
			err  error
			want codes.Code
		}{
			{"converted", rangerconnect.FromConnectError(remote), codes.NotFound},
			// Connect's rule: not forwarded unless the handler says so.
			{"as is", remote, codes.Internal},
		} {
			srv := rangerconnect.NewServer()
			m := unary("/acme.v1.Scan/Run")
			m.Handler = answer(tc.err)
			srv.Register(m)
			_, o := serve(t, srv, path, map[string]string{"Content-Type": "application/json"}, []byte("{}"))
			if o.Code != tc.want {
				t.Errorf("%s %s: code %s, want %s", path, tc.name, o.Code, tc.want)
			}
		}
	}
}

func TestFromConnectErrorKeepsCause(t *testing.T) {
	ce := connect.NewError(connect.CodeDeadlineExceeded, "late").WithCause(context.DeadlineExceeded)
	err := rangerconnect.FromConnectError(ce)
	if status.Code(err) != codes.DeadlineExceeded || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, code %s", err, status.Code(err))
	}
	// The outermost error decides: a Connect error made from a status error
	// keeps its own code.
	outer := connect.NewError(connect.CodeInternal, "x").WithCause(err)
	if got := connect.CodeOf(rangerconnect.ToConnectError(outer)); got != connect.CodeInternal {
		t.Errorf("code %s, want internal", got)
	}
}
