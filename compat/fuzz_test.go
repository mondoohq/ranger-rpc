// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"strings"
	"testing"

	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// fuzzMethods are the HTTP methods a fuzzed request picks from.
var fuzzMethods = []string{http.MethodPost, http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions, http.MethodHead}

// fuzzContentTypes are the content types a fuzzed request picks from, before
// its own.
var fuzzContentTypes = []string{"application/protobuf", "application/json", "application/octet-stream", "application/grpc+proto", ""}

// FuzzWireParity sends the same random request to the ranger server and to
// the bridge, and requires the same answer: status, every header and the
// body. It finds what TestWireParity has no case for:
//
//	go test -run '^$' -fuzz FuzzWireParity -fuzztime 5m .
func FuzzWireParity(f *testing.F) {
	srv := rangerconnect.NewServer()
	compatpbconnect.RegisterCompatServiceHandler(srv, parityService{})
	bridge, err := rangerconnect.NewHandler(srv)
	if err != nil {
		f.Fatal(err)
	}
	legacy := compatpb.NewCompatServiceServer(parityService{})

	pb := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			f.Fatal(err)
		}
		return b
	}
	f.Add(uint8(0), "Echo", uint8(0), "", "", "", "", pb(&compatpb.EchoRequest{Text: "x", BigNumber: 5, Children: map[string]*compatpb.Inner{"a": {Value: 1}}}))
	f.Add(uint8(0), "Echo", uint8(1), "", "application/protobuf", "", "", []byte(`{"text":"x","big_number":"5","tags":["a"]}`))
	f.Add(uint8(0), "Fail", uint8(0), "", "", "", "", pb(&compatpb.FailRequest{Code: 14, Message: "x", RetryAfterMs: 1500}))
	f.Add(uint8(0), "Fail", uint8(1), "", "", "", "", []byte(`{"code":99,"message":"plain"}`))
	f.Add(uint8(0), "Fail", uint8(1), "", "", "", "", []byte(`{"message":"type-url"}`))
	f.Add(uint8(1), "Nothing", uint8(4), "", "", "Request-Timeout", "5S", []byte(nil))
	f.Add(uint8(0), "Nothing/", uint8(1), "text/plain", "", "Request-Timeout", "x", []byte(nil))
	f.Add(uint8(0), "Missing", uint8(1), "", "*/*", "Connect-Protocol-Version", "1", []byte("{}"))
	f.Add(uint8(3), "Echo", uint8(1), "application/json; charset=utf-8", "", "Content-Encoding", "gzip", []byte("{}"))

	f.Fuzz(func(t *testing.T, methodIdx uint8, path string, ctIdx uint8, contentType, accept, hk, hv string, body []byte) {
		method := fuzzMethods[int(methodIdx)%len(fuzzMethods)]
		if contentType == "" {
			contentType = fuzzContentTypes[int(ctIdx)%len(fuzzContentTypes)]
		}
		hdr := http.Header{}
		for _, kv := range [][2]string{{"Content-Type", contentType}, {"Accept", accept}, {hk, hv}} {
			if kv[1] == "" {
				continue
			}
			// net/http refuses these before any handler sees them.
			if !validHeaderName(kv[0]) || !validHeaderValue(kv[1]) {
				return
			}
			hdr.Add(kv[0], kv[1])
		}
		if strings.ContainsAny(path, "?#%\x00\r\n") || !validHeaderValue(path) {
			return
		}

		serve := func(h http.Handler) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, "/", bytes.NewReader(body))
			r.URL.Path = "/CompatService/" + path
			r.RequestURI = r.URL.Path
			r.Header = hdr.Clone()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		want, got := serve(legacy), serve(bridge)
		if want.Code == got.Code && reflect.DeepEqual(want.Header(), got.Header()) && sameBody(path, want, got) {
			return
		}
		if deliberateDifference(want, got, hdr, path, body) {
			return
		}
		t.Errorf("%s /CompatService/%s %v body %q:\nranger  %d %v %q\nconnect %d %v %q",
			method, path, hdr, body, want.Code, want.Header(), want.Body.Bytes(), got.Code, got.Header(), got.Body.Bytes())
	})
}

// sameBody compares two bodies by what they decode to: protojson varies its
// whitespace and protobuf the order of map entries on purpose.
func sameBody(path string, a, b *httptest.ResponseRecorder) bool {
	if bytes.Equal(a.Body.Bytes(), b.Body.Bytes()) {
		return true
	}
	switch a.Header().Get("Content-Type") {
	case "application/json":
		var x, y any
		return json.Unmarshal(a.Body.Bytes(), &x) == nil && json.Unmarshal(b.Body.Bytes(), &y) == nil && reflect.DeepEqual(x, y)
	case "application/protobuf":
		var x, y proto.Message
		switch {
		case a.Code != http.StatusOK:
			x, y = &spb.Status{}, &spb.Status{}
		case path == "Echo":
			x, y = &compatpb.EchoResponse{}, &compatpb.EchoResponse{}
		default:
			x, y = &compatpb.Empty{}, &compatpb.Empty{}
		}
		return proto.Unmarshal(a.Body.Bytes(), x) == nil && proto.Unmarshal(b.Body.Bytes(), y) == nil && proto.Equal(x, y)
	}
	return false
}

// deliberateDifference reports whether the two answers differ as the
// migration guide says they may: a body that does not parse, and a
// Request-Timeout that has already expired.
func deliberateDifference(ranger, bridge *httptest.ResponseRecorder, hdr http.Header, path string, body []byte) bool {
	code := func(w *httptest.ResponseRecorder) codes.Code {
		if w.Header().Get("Content-Type") != "application/protobuf" {
			var m struct{ Code codes.Code }
			if json.Unmarshal(w.Body.Bytes(), &m) != nil {
				return codes.OK
			}
			return m.Code
		}
		// Field 1 only: the message may not be valid UTF-8, which
		// proto.Unmarshal refuses.
		b := w.Body.Bytes()
		for len(b) > 0 {
			num, typ, n := protowire.ConsumeTag(b)
			if n < 0 {
				return codes.OK
			}
			b = b[n:]
			if num == 1 && typ == protowire.VarintType {
				v, _ := protowire.ConsumeVarint(b)
				return codes.Code(v)
			}
			if n = protowire.ConsumeFieldValue(num, typ, b); n < 0 {
				return codes.OK
			}
			b = b[n:]
		}
		return codes.OK
	}
	// ranger sends no body at all for an error JSON cannot carry, such as
	// an Unknown whose message, from the parser, is not UTF-8.
	if ranger.Code == http.StatusInternalServerError && (code(ranger) == codes.Unknown || ranger.Body.Len() == 0) &&
		bridge.Code == http.StatusBadRequest && code(bridge) == codes.InvalidArgument {
		// Only if ranger's generated code cannot read the body either: a
		// body it reads that the bridge refuses would break a client.
		return !rangerReads(path, hdr.Get("Content-Type"), body)
	}
	return hdr.Get("Request-Timeout") != "" && code(bridge) == codes.DeadlineExceeded
}

// rangerReads reports whether ranger's generated server reads body as the
// request of the method at path, as compat.ranger.go does.
func rangerReads(path, contentType string, body []byte) bool {
	var m proto.Message
	switch path {
	case "Echo":
		m = &compatpb.EchoRequest{}
	case "Fail":
		m = &compatpb.FailRequest{}
	case "Nothing":
		m = &compatpb.Empty{}
	default:
		return false
	}
	switch contentType {
	case "application/protobuf", "application/octet-stream", "application/grpc+proto":
		return proto.Unmarshal(body, m) == nil
	}
	return len(body) == 0 || protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(body, m) == nil
}

func validHeaderName(k string) bool {
	if k == "" || textproto.CanonicalMIMEHeaderKey(k) == "Host" {
		return false
	}
	for _, c := range k {
		if c > 0x7e || !(c == '!' || c >= '#' && c <= '\'' || c == '*' || c == '+' || c == '-' || c == '.' ||
			c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= '^' && c <= 'z' || c == '|' || c == '~') {
			return false
		}
	}
	return true
}

func validHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}
