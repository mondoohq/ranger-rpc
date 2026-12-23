// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/emptypb"
)

// FuzzFrameScanner feeds a response body, split anywhere, to the frame
// scanner and the parsers that read its last frame. None may panic, and the
// scanner keeps no more than its limits, whatever the body says.
//
//	go test -run '^$' -fuzz FuzzFrameScanner -fuzztime 1m ./rangerconnect
func FuzzFrameScanner(f *testing.F) {
	frame := func(flags byte, payload []byte) []byte {
		b := make([]byte, frameHeaderSize, frameHeaderSize+len(payload))
		b[0] = flags
		binary.BigEndian.PutUint32(b[1:], uint32(len(payload)))
		return append(b, payload...)
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"error":{"code":"not_found"}}`))
	zw.Close()
	f.Add(uint8(0), uint8(3), false, append(frame(0, []byte{1, 2}), frame(frameConnectEndStream, []byte(`{"error":{"code":"internal","message":"x"}}`))...))
	f.Add(uint8(0), uint8(1), true, frame(frameConnectEndStream|frameCompressed, gz.Bytes()))
	f.Add(uint8(1), uint8(7), false, frame(frameGRPCWebTrailer, []byte("grpc-status: 5\r\ngrpc-message: x\r\n")))
	f.Add(uint8(1), uint8(0), false, []byte{frameGRPCWebTrailer, 0xff, 0xff, 0xff, 0xff, 'g'})

	contentTypes := []string{"application/connect+proto", "application/grpc-web+proto", "application/json"}
	f.Fuzz(func(t *testing.T, ct, split uint8, gzipped bool, body []byte) {
		s := newFrameScanner(contentTypes[int(ct)%len(contentTypes)])
		step := int(split)%64 + 1
		for b := body; len(b) > 0; {
			n := min(step, len(b))
			s.scan(b[:n])
			b = b[n:]
		}
		if s.payload.Len() > maxObservedErrorBody {
			t.Fatalf("kept %d bytes of the last frame, limit %d", s.payload.Len(), maxObservedErrorBody)
		}
		encoding := ""
		if gzipped {
			encoding = "gzip"
		}
		last := s.last(encoding)
		if len(last) > max(maxObservedFrame, maxObservedErrorBody) {
			t.Fatalf("last frame %d bytes", len(last))
		}
		endStreamCode(last)
		grpcWebTrailerCode(last)
		statusFromWireError(body)
		parseRangerStatus("application/json", body)
		parseRangerStatus("application/protobuf", body)
	})
}

// FuzzHandler sends random requests to every kind of path the handler
// serves, with the observer and the switch on. It must not panic, must
// answer with a real HTTP status, and must report every call to a known
// service once, under a procedure name the client cannot invent.
//
//	go test -run '^$' -fuzz FuzzHandler -fuzztime 2m ./rangerconnect
func FuzzHandler(f *testing.F) {
	srv := NewServer()
	srv.Register(
		connect.Method{
			Spec: connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/acme.v1.Scan/Run"},
			Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
				if err := stream.Receive(&emptypb.Empty{}); err != nil {
					return err
				}
				return stream.Send(&emptypb.Empty{})
			},
		},
		connect.Method{
			Spec: connect.Spec{StreamType: connect.StreamTypeServer, Procedure: "/acme.v1.Scan/Watch"},
			Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
				if err := stream.Receive(&emptypb.Empty{}); err != nil {
					return err
				}
				if err := stream.Send(&emptypb.Empty{}); err != nil {
					return err
				}
				return connect.NewError(connect.CodeNotFound, "gone")
			},
		},
	)
	var observed []Observation
	h, err := NewHandler(srv,
		WithLegacy(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
			Percentage(func() int { return 50 })),
		WithObserver(func(_ context.Context, o Observation) { observed = append(observed, o) }))
	if err != nil {
		f.Fatal(err)
	}

	paths := []string{"/Scan/Run", "/acme.v1.Scan/Run", "/acme.v1.Scan/Watch", "/Scan/Watch", "/Scan/", "/acme.v1.Scan/", "/Other/Run", "/"}
	contentTypes := []string{
		"application/json", "application/protobuf", "application/proto", "application/connect+proto",
		"application/connect+json", "application/grpc", "application/grpc+proto", "application/grpc-web+proto", "",
	}
	methods := []string{http.MethodPost, http.MethodGet, http.MethodPut}
	f.Add(uint8(0), uint8(0), uint8(0), "", "", "", []byte("{}"))
	f.Add(uint8(1), uint8(3), uint8(0), "", "Connect-Protocol-Version", "1", []byte{0, 0, 0, 0, 0})
	f.Add(uint8(2), uint8(7), uint8(0), "", "Te", "trailers", []byte{0, 0, 0, 0, 0})
	f.Add(uint8(1), uint8(0), uint8(1), "?encoding=json&message=%7B%7D", "", "", []byte(nil))
	f.Add(uint8(0), uint8(1), uint8(0), "", "Request-Timeout", "1n", []byte{})

	known := map[string]bool{"/acme.v1.Scan/Run": true, "/acme.v1.Scan/Watch": true, "/acme.v1.Scan/" + UnknownMethod: true}
	f.Fuzz(func(t *testing.T, pathIdx, ctIdx, methodIdx uint8, suffix, hk, hv string, body []byte) {
		path := paths[int(pathIdx)%len(paths)]
		if strings.ContainsAny(suffix, "#\x00\r\n ") || strings.ContainsAny(hk, ":\x00\r\n ") || strings.ContainsAny(hv, "\x00\r\n") {
			return
		}
		r := httptest.NewRequest(methods[int(methodIdx)%len(methods)], "/", bytes.NewReader(body))
		r.URL.Path = path
		if q, ok := strings.CutPrefix(suffix, "?"); ok {
			r.URL.RawQuery = q
		} else {
			r.URL.Path += suffix
		}
		if ct := contentTypes[int(ctIdx)%len(contentTypes)]; ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		if hk != "" && http.CanonicalHeaderKey(hk) != "Host" {
			r.Header.Set(hk, hv)
		}
		observed = observed[:0]
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		if w.Code < 100 || w.Code > 599 {
			t.Fatalf("HTTP %d", w.Code)
		}
		if len(observed) > 1 {
			t.Fatalf("%d observations", len(observed))
		}
		for _, o := range observed {
			if !known[o.Procedure] {
				t.Fatalf("procedure %q reported", o.Procedure)
			}
		}
		if strings.HasPrefix(r.URL.Path, "/Other/") || r.URL.Path == "/" {
			if len(observed) != 0 || w.Code != http.StatusNotFound {
				t.Fatalf("unknown service: HTTP %d, %d observations", w.Code, len(observed))
			}
		}
	})
}
