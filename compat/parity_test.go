// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"go.mondoo.com/ranger-rpc/status"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// parityService adds the things handlers do besides returning a message or a
// status error.
type parityService struct{ service }

func (s parityService) Fail(ctx context.Context, req *compatpb.FailRequest) (*compatpb.Empty, error) {
	switch req.GetMessage() {
	case "plain":
		return nil, errors.New("db: no such asset")
	case "wrapped":
		return nil, fmt.Errorf("load asset: %w", status.Error(codes.NotFound, "gone"))
	case "canceled":
		return nil, context.Canceled
	case "deadline":
		return nil, context.DeadlineExceeded
	case "nil":
		return nil, nil
	case "type-url":
		// A detail whose type URL is not type.googleapis.com/<name>.
		return nil, status.ErrorProto(&spb.Status{Code: int32(codes.NotFound), Message: "gone", Details: []*anypb.Any{
			{TypeUrl: "example.com/google.rpc.RetryInfo", Value: []byte{0xa, 0x2, 0x8, 0x3}},
		}})
	case "bad-utf8":
		return nil, status.Error(codes.NotFound, "gone \xff")
	}
	return s.service.Fail(ctx, req)
}

// wireResponse is what a client can see of a response.
type wireResponse struct {
	Status                                   int
	Proto                                    string
	ContentType, ContentEncoding, RetryAfter string
	// ContentLength is -1 for a chunked or unannounced body.
	ContentLength    int64
	TransferEncoding []string
	Body             any
}

func exchange(t *testing.T, hc *http.Client, method, url string, hdr http.Header, body []byte) wireResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = hdr.Clone()
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	r := wireResponse{
		Status:           resp.StatusCode,
		Proto:            resp.Proto,
		ContentLength:    resp.ContentLength,
		TransferEncoding: resp.TransferEncoding,
		ContentType:      resp.Header.Get("Content-Type"),
		ContentEncoding:  resp.Header.Get("Content-Encoding"),
		RetryAfter:       resp.Header.Get("Retry-After"),
		Body:             payload,
	}
	if r.ContentType == "application/json" {
		// protojson varies its whitespace on purpose.
		var v any
		if json.Unmarshal(payload, &v) == nil {
			r.Body = v
		}
	}
	return r
}

// TestWireParity sends the same raw requests to the ranger server and to the
// Connect engine behind rangerconnect, with no option that a service would
// have to know about, and requires the same answer: HTTP status, content
// type, encoding, Retry-After and body. The generated clients of the matrix
// are well behaved; this is for every other caller in the field.
func TestWireParity(t *testing.T) {
	newBridge := func(opts ...rangerconnect.Option) http.Handler {
		srv := rangerconnect.NewServer()
		compatpbconnect.RegisterCompatServiceHandler(srv, parityService{})
		h, err := rangerconnect.NewHandler(srv, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	want := startServer(t, compatpb.NewCompatServiceServer(parityService{}), false)
	bridges := map[string]http.Handler{
		"default":            newBridge(),
		"ranger paths only":  newBridge(rangerconnect.WithoutConnectPaths()),
		"connect header req": newBridge(rangerconnect.WithHTTPOptions(connecthttp.WithRequireConnectProtocolHeader())),
	}

	type request struct {
		name, method, path string
		hdr                http.Header
		body               []byte
	}
	var requests []request
	add := func(name, rpc string, hdr http.Header, body []byte) {
		requests = append(requests, request{name, http.MethodPost, rpc, hdr, body})
	}
	pb := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	protoHdr := http.Header{"Content-Type": {"application/protobuf"}, "Accept": {"application/protobuf"}}
	jsonHdr := http.Header{"Content-Type": {"application/json"}}
	with := func(h http.Header, kv ...string) http.Header {
		h = h.Clone()
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}

	// Every content type ranger reads, and some it does not, with every kind
	// of Accept header: ranger picks the response's encoding from both.
	jsonBody := []byte(`{"text":"x","big_number":"5","not_a_field":1}`)
	for _, ct := range []string{
		"application/protobuf", "application/octet-stream", "application/grpc+proto",
		"application/json", "application/json; charset=utf-8", "application/json;", "Application/JSON", "",
		"application/protobuf; charset=utf-8", "text/plain", "application/proto", "application/x-www-form-urlencoded",
	} {
		for _, accept := range []string{"", "application/protobuf", "application/json", "*/*", "application/json, text/plain, */*", "text/html"} {
			hdr := http.Header{}
			if ct != "" {
				hdr.Set("Content-Type", ct)
			}
			if accept != "" {
				hdr.Set("Accept", accept)
			}
			echo, fail := jsonBody, []byte(`{"code":5,"message":"gone","retry_after_ms":1500}`)
			switch ct {
			case "application/protobuf", "application/octet-stream", "application/grpc+proto":
				echo = pb(&compatpb.EchoRequest{Text: "x", BigNumber: 5})
				fail = pb(&compatpb.FailRequest{Code: 5, Message: "gone", RetryAfterMs: 1500})
			}
			name := fmt.Sprintf("content-type %q accept %q", ct, accept)
			add(name, "Echo", hdr, echo)
			add(name, "Nothing", hdr, nil)
			add(name, "Fail", hdr, fail)
			add(name, "Missing", hdr, nil)
		}
	}

	// Every status code, one past the known ones, and errors that are not
	// status errors.
	for c := codes.Canceled; c <= codes.Unauthenticated+1; c++ {
		add("code "+c.String(), "Fail", protoHdr, pb(&compatpb.FailRequest{Code: int32(c), Message: "x"}))
	}
	for _, kind := range []string{"plain", "wrapped", "canceled", "deadline", "nil", "type-url", "bad-utf8"} {
		add("error "+kind, "Fail", protoHdr, pb(&compatpb.FailRequest{Message: kind}))
		add("error "+kind+" json", "Fail", jsonHdr, []byte(`{"message":"`+kind+`"}`))
	}

	// Headers that mean something to Connect and nothing to ranger.
	echo := pb(&compatpb.EchoRequest{Text: "x"})
	for _, kv := range [][]string{
		{"Accept-Encoding", "gzip"},
		{"Content-Encoding", "identity"},
		{"Content-Encoding", "utf-8"},
		{"Connect-Protocol-Version", "9"},
		{"Connect-Timeout-Ms", "nope"},
		{"Request-Timeout", "5S"},
		{"Request-Timeout", "nope"},
	} {
		add("header "+kv[0]+": "+kv[1], "Echo", with(protoHdr, kv...), echo)
	}
	// Headers as the handler sees them, through ranger metadata.
	for _, h := range []string{"Content-Type", "Accept", "Accept-Encoding", "User-Agent", "X-Custom"} {
		add("metadata "+h, "Echo", with(protoHdr, "Accept-Encoding", "gzip", "User-Agent", "cnspec/1", "X-Custom", "v"),
			pb(&compatpb.EchoRequest{EchoHeaders: []string{h}}))
	}

	// Paths that name the service, but no method it can have.
	for _, p := range []string{"", "Nothing/", "Nothing/x", "nothing"} {
		add("path "+p, p, protoHdr, nil)
		add("path "+p+" json", p, jsonHdr, nil)
	}
	// ranger checks the content type, then the method, then the timeout.
	add("bad timeout, missing method", "Missing", with(protoHdr, "Request-Timeout", "nope"), nil)
	add("bad timeout, bad content type", "Echo", http.Header{"Content-Type": {"text/plain"}, "Request-Timeout": {"nope"}}, nil)

	// ranger never looked at the HTTP method.
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		requests = append(requests,
			request{"method " + m, m, "Nothing", http.Header{}, nil},
			request{"method " + m + " json", m, "Echo", jsonHdr, jsonBody})
	}

	// ranger had no size limit.
	add("6 MiB", "Echo", protoHdr, pb(&compatpb.EchoRequest{Padding: bytes.Repeat([]byte{'x'}, 6<<20)}))

	for name, h := range bridges {
		ts := startServer(t, h, false)
		// Clients in the field use both; net/http answers each its own way
		// (chunking, Content-Length), so both must match.
		for proto, client := range map[string]func(*httptest.Server) *http.Client{"HTTP/2": (*httptest.Server).Client, "HTTP/1.1": http1Client} {
			t.Run(name+"/"+proto, func(t *testing.T) {
				for _, r := range requests {
					path := "/api/CompatService/" + r.path
					w := exchange(t, client(want), r.method, want.URL+path, r.hdr, r.body)
					g := exchange(t, client(ts), r.method, ts.URL+path, r.hdr, r.body)
					if !reflect.DeepEqual(w, g) {
						t.Errorf("%s %s:\nranger  %s\nconnect %s", r.path, r.name, show(w), show(g))
					}
				}
				t.Logf("%d requests", len(requests))
			})
		}
	}
}

// http1Client is ts.Client() without HTTP/2.
func http1Client(ts *httptest.Server) *http.Client {
	tr := ts.Client().Transport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return &http.Client{Transport: tr}
}

func show(r wireResponse) string {
	body := fmt.Sprintf("%q", r.Body)
	return fmt.Sprintf("%s %d %q enc=%q retry=%q length=%d te=%q %s", r.Proto, r.Status, r.ContentType, r.ContentEncoding, r.RetryAfter, r.ContentLength, r.TransferEncoding, truncate(body, 120))
}

// A body that does not parse is the one answer that differs on purpose: the
// call fails either way, but ranger blamed the server (HTTP 500, Unknown)
// where Connect blames the request (HTTP 400, InvalidArgument).
func TestMalformedBody(t *testing.T) {
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, parityService{})
	h, err := rangerconnect.NewHandler(srv)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		handler http.Handler
		status  int
	}{
		{compatpb.NewCompatServiceServer(parityService{}), http.StatusInternalServerError},
		{h, http.StatusBadRequest},
	} {
		ts := startServer(t, tc.handler, false)
		for _, req := range []struct{ contentType, body, answer string }{
			{"application/protobuf", "\xff\xff", "application/protobuf"},
			{"application/json", `{"text":`, "application/json"},
			// Valid protobuf, but with a parameter ranger reads it as JSON.
			{"application/protobuf; charset=utf-8", "\n\x01x", "application/json"},
		} {
			r := exchange(t, ts.Client(), http.MethodPost, ts.URL+"/api/CompatService/Echo", http.Header{"Content-Type": {req.contentType}}, []byte(req.body))
			if r.Status != tc.status || r.ContentType != req.answer {
				t.Errorf("%s: %s, want HTTP %d %s", req.contentType, show(r), tc.status, req.answer)
			}
		}
	}
}

// A body limit in front of the server, such as http.MaxBytesHandler, fails
// the call as ranger did: HTTP 500 DataLoss, not Connect's 429.
func TestBodyLimitInFrontParity(t *testing.T) {
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, parityService{})
	h, err := rangerconnect.NewHandler(srv)
	if err != nil {
		t.Fatal(err)
	}
	want := startServer(t, http.MaxBytesHandler(compatpb.NewCompatServiceServer(parityService{}), 64), false)
	got := startServer(t, http.MaxBytesHandler(h, 64), false)
	body, err := proto.Marshal(&compatpb.EchoRequest{Padding: bytes.Repeat([]byte{'x'}, 1<<10)})
	if err != nil {
		t.Fatal(err)
	}
	hdr := http.Header{"Content-Type": {"application/protobuf"}}
	w := exchange(t, want.Client(), http.MethodPost, want.URL+"/api/CompatService/Echo", hdr, body)
	g := exchange(t, got.Client(), http.MethodPost, got.URL+"/api/CompatService/Echo", hdr, body)
	if !reflect.DeepEqual(w, g) {
		t.Errorf("ranger  %s\nconnect %s", show(w), show(g))
	}
}

// A deadline the caller sends applies to the handler on both engines.
func TestRequestTimeoutParity(t *testing.T) {
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, parityService{})
	h, err := rangerconnect.NewHandler(srv)
	if err != nil {
		t.Fatal(err)
	}
	for name, handler := range map[string]http.Handler{"ranger": compatpb.NewCompatServiceServer(parityService{}), "connect": h} {
		ts := startServer(t, handler, false)
		hdr := http.Header{"Content-Type": {"application/json"}, "Request-Timeout": {fmt.Sprintf("%dm", time.Minute.Milliseconds())}}
		r := exchange(t, ts.Client(), http.MethodPost, ts.URL+"/api/CompatService/Echo", hdr, []byte("{}"))
		if m, _ := r.Body.(map[string]any); m["has_deadline"] != true {
			t.Errorf("%s: %s, want has_deadline", name, show(r))
		}
	}
}
