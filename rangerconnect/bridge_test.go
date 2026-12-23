// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/metadata"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"go.mondoo.com/ranger-rpc/status"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// call sends one request through h and returns the response.
func call(h http.Handler, method, path string, hdr map[string]string, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func newHandler(t *testing.T, srv *connect.Server, opts ...rangerconnect.Option) http.Handler {
	t.Helper()
	h, err := rangerconnect.NewHandler(srv, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// rangerStatus reads a ranger JSON error body.
func rangerStatus(t *testing.T, w *httptest.ResponseRecorder) *spb.Status {
	t.Helper()
	var st spb.Status
	if err := protojson.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatalf("HTTP %d %q: %v", w.Code, w.Body.String(), err)
	}
	return &st
}

var jsonHdr = map[string]string{"Content-Type": "application/json"}

// A Connect GET carries its message in the URL, where rangerguard's
// certificate authenticator, which signs the body, does not see it. The
// Connect paths refuse GET until a server opts in.
func TestConnectGET(t *testing.T) {
	m := unary("/acme.v1.Scan/Peek")
	m.Spec.IdempotencyLevel = connect.IdempotencyNoSideEffects
	m.Handler = answer(nil)
	srv := rangerconnect.NewServer()
	srv.Register(m)

	get := "/acme.v1.Scan/Peek?encoding=json&message=%7B%7D"
	if w := call(newHandler(t, srv), http.MethodGet, get, nil, ""); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
		t.Errorf("default: HTTP %d Allow %q, want 405 POST", w.Code, w.Header().Get("Allow"))
	}
	if w := call(newHandler(t, srv, rangerconnect.WithConnectGET()), http.MethodGet, get, nil, ""); w.Code != http.StatusOK {
		t.Errorf("WithConnectGET: HTTP %d %s, want 200", w.Code, w.Body)
	}
	// ranger paths never looked at the method, and still do not.
	if w := call(newHandler(t, srv), http.MethodGet, "/Scan/Peek", jsonHdr, "{}"); w.Code != http.StatusOK {
		t.Errorf("ranger path: HTTP %d %s, want 200", w.Code, w.Body)
	}
}

// ranger has no streaming methods, so a ranger client calling one gets what
// ranger answers for any method it lacks.
func TestRangerPathStreamingMethod(t *testing.T) {
	srv := rangerconnect.NewServer()
	srv.Register(unary("/acme.v1.Scan/Run"), connect.Method{
		Spec:    connect.Spec{StreamType: connect.StreamTypeServer, Procedure: "/acme.v1.Scan/Watch"},
		Handler: answer(nil),
	})
	w := call(newHandler(t, srv), http.MethodPost, "/Scan/Watch", jsonHdr, "{}")
	if st := rangerStatus(t, w); w.Code != http.StatusNotFound || st.GetCode() != int32(codes.NotFound) || st.GetMessage() != "method not defined" {
		t.Errorf("HTTP %d %s, want 404 method not defined", w.Code, w.Body)
	}
}

// A ranger path without a method name gets ranger's answer.
func TestRangerPathWithoutMethod(t *testing.T) {
	srv := rangerconnect.NewServer()
	srv.Register(unary("/acme.v1.Scan/Run"))
	for _, path := range []string{"/Scan/", "/Scan/Run/", "/Scan/Run/x"} {
		w := call(newHandler(t, srv), http.MethodPost, path, jsonHdr, "{}")
		if st := rangerStatus(t, w); w.Code != http.StatusNotFound || st.GetMessage() != "method not defined" {
			t.Errorf("%s: HTTP %d %s, want 404 method not defined", path, w.Code, w.Body)
		}
	}
}

// deadline is a handler that reports whether its context has a deadline
// and ranger metadata, as the message of a NotFound error.
func deadline(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
	if err := stream.Receive(&emptypb.Empty{}); err != nil {
		return err
	}
	_, hasDeadline := ctx.Deadline()
	_, hasMetadata := metadata.FromIncomingContext(ctx)
	return status.Errorf(codes.NotFound, "deadline=%t metadata=%t", hasDeadline, hasMetadata)
}

func TestRequestTimeout(t *testing.T) {
	m := unary("/acme.v1.Scan/Run")
	m.Handler = deadline
	srv := rangerconnect.NewServer()
	srv.Register(m)
	timeout := map[string]string{"Content-Type": "application/json", "Request-Timeout": "60S"}

	for _, tc := range []struct {
		name string
		opts []rangerconnect.Option
		path string
		hdr  map[string]string
		want string
	}{
		{"ranger path", nil, "/Scan/Run", timeout, "deadline=true metadata=true"},
		// The option drops the metadata, not the deadline.
		{"without metadata", []rangerconnect.Option{rangerconnect.WithoutRangerMetadata()}, "/Scan/Run", timeout, "deadline=true metadata=false"},
		{"without metadata or timeout", []rangerconnect.Option{rangerconnect.WithoutRangerMetadata()}, "/Scan/Run", jsonHdr, "deadline=false metadata=false"},
		// Connect clients set deadlines their own way; a value that does
		// not parse is no error for them.
		{"connect path", nil, "/acme.v1.Scan/Run", map[string]string{"Content-Type": "application/json", "Request-Timeout": "nope"}, "deadline=false metadata=true"},
	} {
		w := call(newHandler(t, srv, tc.opts...), http.MethodPost, tc.path, tc.hdr, "{}")
		if !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: HTTP %d %s, want %s", tc.name, w.Code, w.Body, tc.want)
		}
	}
}

// ranger checks the content type, then the method, then Request-Timeout.
func TestRangerCheckOrder(t *testing.T) {
	srv := rangerconnect.NewServer()
	srv.Register(unary("/acme.v1.Scan/Run"))
	h := newHandler(t, srv)
	for _, tc := range []struct {
		path, contentType, want string
	}{
		{"/Scan/Missing", "application/json", "method not defined"},
		{"/Scan/Run", "text/plain", `unexpected content-type: "text/plain"`},
		{"/Scan/Run", "application/json", "invalid rpc-timeout: nope"},
	} {
		w := call(h, http.MethodPost, tc.path, map[string]string{"Content-Type": tc.contentType, "Request-Timeout": "nope"}, "{}")
		if st := rangerStatus(t, w); st.GetMessage() != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.path, tc.contentType, st.GetMessage(), tc.want)
		}
	}
}

// On a ranger path, the interceptors and the handler see the headers the
// client sent, not those the bridge rewrote for Connect.
func TestRangerPathRequestHeader(t *testing.T) {
	var seen []http.Header
	record := func(ctx context.Context) {
		info, _ := connect.CallInfoForServerContext(ctx)
		hdr := http.Header{}
		for k, vs := range info.RequestHeader().All() {
			hdr[k] = append([]string(nil), vs...)
		}
		seen = append(seen, hdr)
	}
	interceptor := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			record(ctx)
			return next(ctx, spec, stream)
		}
	}
	m := unary("/acme.v1.Scan/Run")
	m.Handler = func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		record(ctx)
		return answer(nil)(ctx, spec, stream)
	}
	srv := rangerconnect.NewServer(interceptor)
	srv.Register(m)

	sent := map[string]string{
		"Content-Type":    "application/json",
		"Accept":          "application/protobuf",
		"Accept-Encoding": "gzip",
		"X-Custom":        "v",
	}
	w := call(newHandler(t, srv), http.MethodPost, "/Scan/Run", sent, "{}")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/protobuf" {
		t.Fatalf("HTTP %d %q %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	if len(seen) != 2 {
		t.Fatalf("seen %d times, want 2", len(seen))
	}
	for i, hdr := range seen {
		for k, v := range sent {
			if got := hdr.Get(k); got != v {
				t.Errorf("%d: %s = %q, want %q", i, k, got, v)
			}
		}
		if got := hdr.Get("Connect-Protocol-Version"); got != "" {
			t.Errorf("%d: Connect-Protocol-Version = %q, want none", i, got)
		}
	}
}

// A ranger client gets an error's details as the handler made them, type
// URL included.
func TestRangerPathErrorAsReturned(t *testing.T) {
	detail := &anypb.Any{TypeUrl: "example.com/acme.v1.Thing", Value: []byte{8, 1}}
	m := unary("/acme.v1.Scan/Run")
	m.Handler = func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		if err := stream.Receive(&emptypb.Empty{}); err != nil {
			return err
		}
		return status.ErrorProto(&spb.Status{Code: int32(codes.NotFound), Message: "gone", Details: []*anypb.Any{detail}})
	}
	srv := rangerconnect.NewServer()
	srv.Register(m)
	// JSON cannot carry a detail of an unknown type; protobuf can.
	w := call(newHandler(t, srv), http.MethodPost, "/Scan/Run", map[string]string{"Content-Type": "application/protobuf"}, "")
	var st spb.Status
	if err := proto.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusNotFound || len(st.GetDetails()) != 1 || st.GetDetails()[0].GetTypeUrl() != detail.TypeUrl {
		t.Errorf("HTTP %d %s, want 404 with detail %s", w.Code, w.Body, detail.TypeUrl)
	}
}

// failingBody fails to read, as a body over an http.MaxBytesHandler's
// limit does.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, &http.MaxBytesError{Limit: 1} }
func (failingBody) Close() error             { return nil }

// ranger answers a body it cannot read with DataLoss, whatever the reason.
func TestRangerPathBodyReadError(t *testing.T) {
	m := unary("/acme.v1.Scan/Run")
	m.Handler = answer(nil)
	srv := rangerconnect.NewServer()
	srv.Register(m)
	r := httptest.NewRequest(http.MethodPost, "/Scan/Run", nil)
	r.Body = io.NopCloser(failingBody{})
	r.ContentLength = 10
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	newHandler(t, srv).ServeHTTP(w, r)
	st := rangerStatus(t, w)
	if w.Code != http.StatusInternalServerError || st.GetCode() != int32(codes.DataLoss) || st.GetMessage() != "unrecoverable data loss or corruption" {
		t.Errorf("HTTP %d %s, want 500 DataLoss", w.Code, w.Body)
	}
}
