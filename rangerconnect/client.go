// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package rangerconnect

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2/connecthttp"
	"go.mondoo.com/ranger-rpc"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/status"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// HTTPClientFunc adapts a function to connecthttp.HTTPClient.
type HTTPClientFunc func(*http.Request) (*http.Response, error)

func (f HTTPClientFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

// PluginHTTPClient runs ranger ClientPlugins under a Connect client: each
// request gets the plugins' headers, computed over the exact bytes of its
// body, as ranger's own client computes them. Request signing
// (plugins/authentication/cert) therefore verifies on the server unchanged.
func PluginHTTPClient(next connecthttp.HTTPClient, plugins ...ranger.ClientPlugin) connecthttp.HTTPClient {
	if len(plugins) == 0 {
		return next
	}
	return HTTPClientFunc(func(r *http.Request) (*http.Response, error) {
		body, err := readBody(r)
		if err != nil {
			return nil, err
		}
		for _, p := range plugins {
			for k, v := range p.GetHeader(body) {
				r.Header[k] = v
			}
		}
		return next.Do(r)
	})
}

// RangerWire makes a Connect client speak the ranger protocol, for servers
// that have not moved to Connect yet. Use it with the Connect protocol and
// either codec (the default, or connecthttp.WithProtoJSON()):
//
//   - the path /<package>.<Service>/<Method> becomes /<Service>/<Method>;
//   - application/proto becomes application/protobuf, both ways;
//   - Connect-Timeout-Ms becomes ranger's Request-Timeout, which ranger's
//     server applies to the handler's context;
//   - a ranger error, a google.rpc.Status, becomes a Connect error with the
//     same code, message and details.
//
// It lets a client move to Connect-generated code before every server it
// calls has moved, and drop the wrapper once they have.
func RangerWire(next connecthttp.HTTPClient) connecthttp.HTTPClient {
	return HTTPClientFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		if service, method, ok := splitTail(r.URL.Path); ok {
			prefix := strings.TrimSuffix(r.URL.Path, service+"/"+method)
			r.URL.Path = prefix + service[strings.LastIndex(service, ".")+1:] + "/" + method
			r.URL.RawPath = ""
		}
		if ct := r.Header.Get("Content-Type"); ct == "application/proto" {
			r.Header.Set("Content-Type", ranger.ContentTypeProtobuf)
			r.Header.Set("Accept", ranger.ContentTypeProtobuf)
		}
		if ms := r.Header.Get("Connect-Timeout-Ms"); ms != "" {
			r.Header.Set("Request-Timeout", ms+"m")
		}

		resp, err := next.Do(r)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == ranger.ContentTypeProtobuf {
				resp.Header.Set("Content-Type", "application/proto")
			}
			return resp, nil
		}
		return connectErrorResponse(resp)
	})
}

// connectErrorResponse rewrites a ranger error response as a Connect unary
// error response.
func connectErrorResponse(resp *http.Response) (*http.Response, error) {
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	p := parseRangerStatus(resp.Header.Get("Content-Type"), payload)
	if p == nil {
		msg := string(payload)
		if msg == "" {
			msg = resp.Status
		}
		p = &spb.Status{Code: int32(status.CodeFromHTTPStatus(resp.StatusCode)), Message: msg}
	}
	body, err := wireErrorFromStatus(p)
	if err != nil {
		return nil, err
	}
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Del("Content-Encoding")
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.ContentLength = int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// parseRangerStatus reads ranger's error body, a google.rpc.Status in the
// response's encoding. It returns nil for anything else, such as a proxy's
// HTML page.
func parseRangerStatus(contentType string, payload []byte) *spb.Status {
	var p spb.Status
	mt, _, _ := mime.ParseMediaType(contentType)
	switch mt {
	case ranger.ContentTypeJson:
		if protojson.Unmarshal(payload, &p) != nil {
			return nil
		}
	case ranger.ContentTypeProtobuf:
		if proto.Unmarshal(payload, &p) != nil {
			return nil
		}
	default:
		return nil
	}
	if codes.Code(p.GetCode()) == codes.OK {
		return nil
	}
	return &p
}

func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.ContentLength = int64(len(body))
	return body, nil
}

// splitTail returns the last two segments of path.
func splitTail(path string) (service, method string, ok bool) {
	i := strings.LastIndex(path, "/")
	if i <= 0 {
		return "", "", false
	}
	j := strings.LastIndex(path[:i], "/")
	if j < 0 {
		return "", "", false
	}
	service, method = path[j+1:i], path[i+1:]
	return service, method, service != "" && method != ""
}
