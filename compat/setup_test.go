// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/rs/zerolog"
	"go.mondoo.com/ranger-rpc"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	helloworld "go.mondoo.com/ranger-rpc/examples/rangerguard"
	"go.mondoo.com/ranger-rpc/metadata"
	"go.mondoo.com/ranger-rpc/plugins/authentication"
	"go.mondoo.com/ranger-rpc/plugins/authentication/cert"
	"go.mondoo.com/ranger-rpc/plugins/authorization"
	"go.mondoo.com/ranger-rpc/plugins/authorization/always"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"go.mondoo.com/ranger-rpc/status"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// ---------------------------------------------------------------------------
// The service. One implementation serves every server kind: ranger's
// generated interface and Connect v2's generated handler interface have the
// same method shapes. It is written the way ranger services are written
// today: ranger status errors, headers read from ranger metadata, the user
// read from rangerguard.
// ---------------------------------------------------------------------------

type service struct{}

var (
	_ compatpb.CompatService               = service{}
	_ compatpbconnect.CompatServiceHandler = service{}
)

func (service) Echo(ctx context.Context, req *compatpb.EchoRequest) (*compatpb.EchoResponse, error) {
	resp := &compatpb.EchoResponse{Echo: req, Headers: map[string]string{}}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		for _, h := range req.GetEchoHeaders() {
			if v := md.First(h); v != "" {
				resp.Headers[h] = v
			}
		}
	}
	_, resp.HasDeadline = ctx.Deadline()
	if u, ok := rangerguard.UserFromContext(ctx); ok {
		resp.Subject = u.GetSubject()
	}
	return resp, nil
}

func (service) Fail(_ context.Context, req *compatpb.FailRequest) (*compatpb.Empty, error) {
	st := status.New(codes.Code(req.GetCode()), req.GetMessage())
	if ms := req.GetRetryAfterMs(); ms > 0 {
		withDetails, err := st.WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(time.Duration(ms) * time.Millisecond)})
		if err != nil {
			return nil, err
		}
		st = withDetails
	}
	return nil, st.Err()
}

func (service) Nothing(context.Context, *compatpb.Empty) (*compatpb.Empty, error) {
	return &compatpb.Empty{}, nil
}

// ---------------------------------------------------------------------------
// Servers.
// ---------------------------------------------------------------------------

type serverKind struct {
	name string
	desc string
	// handler serves the service at the root; the harness mounts it under
	// /api/ with http.StripPrefix, as services are mounted in production.
	handler func() http.Handler
}

var serverKinds = []serverKind{
	{
		name: "ranger",
		desc: "ranger-rpc generated server (today's servers)",
		handler: func() http.Handler {
			return compatpb.NewCompatServiceServer(service{})
		},
	},
	{
		name: "connect",
		desc: "stock Connect v2 handler, same implementation, no adapter",
		handler: func() http.Handler {
			srv := connect.NewServer()
			compatpbconnect.RegisterCompatServiceHandler(srv, service{})
			mux := http.NewServeMux()
			connecthttp.Mount(mux, srv)
			return mux
		},
	},
	{
		name: "bridge",
		desc: "Connect v2 handler behind rangerconnect.NewHandler (proposed), read limit raised to 32 MiB",
		handler: func() http.Handler {
			srv := rangerconnect.NewServer()
			compatpbconnect.RegisterCompatServiceHandler(srv, service{})
			// Connect refuses messages over 4 MiB by default; ranger had no
			// limit. A migrated service has to pick one deliberately.
			h, err := rangerconnect.NewHandler(srv, rangerconnect.WithHTTPOptions(connecthttp.WithReadMaxBytes(32<<20)))
			if err != nil {
				panic(err)
			}
			return h
		},
	},
	{
		name: "switch",
		desc: "the bridge with the ranger server behind it (rangerconnect.WithLegacy), flag set to the ranger engine",
		handler: func() http.Handler {
			srv := rangerconnect.NewServer()
			compatpbconnect.RegisterCompatServiceHandler(srv, service{})
			h, err := rangerconnect.NewHandler(srv,
				rangerconnect.WithHTTPOptions(connecthttp.WithReadMaxBytes(32<<20)),
				rangerconnect.WithLegacy(compatpb.NewCompatServiceServer(service{}), rangerconnect.Fixed(rangerconnect.EngineRanger)))
			if err != nil {
				panic(err)
			}
			return h
		},
	},
}

const (
	certFile       = "../examples/rangerguard/server/cert.pem"
	privateKeyFile = "../examples/rangerguard/server/private-key.p8"
	certSubject    = "testsubject"
)

// startServer serves h under /api/ over TLS with HTTP/2 enabled (gRPC needs
// it; the other clients negotiate it too, as they do against production).
// With guard, rangerguard with the certificate authenticator wraps it all,
// as it wraps the ranger mux in production.
func startServer(t *testing.T, h http.Handler, guard bool) *httptest.Server {
	mux := http.NewServeMux()
	mux.Handle("/api/", http.StripPrefix("/api", h))
	var root http.Handler = mux
	if guard {
		ks := helloworld.NewKeystore()
		if err := ks.Load(certFile); err != nil {
			t.Fatal(err)
		}
		root = rangerguard.New(rangerguard.Options{
			Authenticators: []authentication.Authenticator{cert.New(cert.Config{KeyStore: ks})},
			Authorizors:    []authorization.Authorizor{always.Allow()},
		}, mux)
	}
	srv := httptest.NewUnstartedServer(root)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// ---------------------------------------------------------------------------
// Clients.
// ---------------------------------------------------------------------------

// caller is what every client kind provides: the service's methods, plus a
// call to a method the server does not have.
type caller interface {
	Echo(context.Context, *compatpb.EchoRequest) (*compatpb.EchoResponse, error)
	Fail(context.Context, *compatpb.FailRequest) (*compatpb.Empty, error)
	Nothing(context.Context, *compatpb.Empty) (*compatpb.Empty, error)
	Missing(context.Context) error
}

type clientEnv struct {
	baseURL string // https://host/api
	http    *recorder
	plugins []ranger.ClientPlugin
}

type clientKind struct {
	name string
	desc string
	// rangerJSON: the client reads ranger's JSON (proto field names).
	rangerJSON bool
	build      func(env clientEnv) caller
}

const missingMethod = "Missing"

var clientKinds = []clientKind{
	{
		name: "ranger",
		desc: "ranger-rpc generated client, protobuf (cnspec/mql in the field)",
		build: func(env clientEnv) caller {
			c, err := compatpb.NewCompatServiceClient(env.baseURL+"/", env.http, env.plugins...)
			if err != nil {
				panic(err)
			}
			return rangerCaller{c, env}
		},
	},
	{
		name:       "ranger-json",
		rangerJSON: true,
		desc:       "plain HTTP JSON against the ranger API (curl, scripts, browsers)",
		build: func(env clientEnv) caller {
			return &jsonCaller{env: env}
		},
	},
	{
		name: "connect",
		desc: "Connect v2 generated client, Connect protocol, protobuf",
		build: func(env clientEnv) caller {
			return newConnectCaller(env, rangerconnect.PluginHTTPClient(env.http, env.plugins...))
		},
	},
	{
		name: "connect-json",
		desc: "Connect v2 generated client, Connect protocol, JSON",
		build: func(env clientEnv) caller {
			return newConnectCaller(env, rangerconnect.PluginHTTPClient(env.http, env.plugins...), connecthttp.WithProtoJSON())
		},
	},
	{
		name: "grpc",
		desc: "Connect v2 generated client, gRPC protocol",
		build: func(env clientEnv) caller {
			return newConnectCaller(env, rangerconnect.PluginHTTPClient(env.http, env.plugins...), connecthttp.WithGRPC())
		},
	},
	{
		name: "connect+wire",
		desc: "Connect v2 generated client over rangerconnect.RangerWire (speaks ranger)",
		build: func(env clientEnv) caller {
			return newConnectCaller(env, rangerconnect.RangerWire(rangerconnect.PluginHTTPClient(env.http, env.plugins...)))
		},
	},
}

// rangerCaller is the generated ranger client.
type rangerCaller struct {
	*compatpb.CompatServiceClient
	env clientEnv
}

func (c rangerCaller) Missing(ctx context.Context) error {
	var rc ranger.Client
	rc.AddPlugins(c.env.plugins...)
	return rc.DoClientRequest(ctx, c.env.http, c.env.baseURL+"/CompatService/"+missingMethod, &compatpb.Empty{}, &compatpb.Empty{})
}

// connectCaller is the generated Connect v2 client.
type connectCaller struct {
	compatpbconnect.CompatServiceClient
	conn *connect.Client
}

func newConnectCaller(env clientEnv, hc connecthttp.HTTPClient, opts ...connecthttp.Option) connectCaller {
	opts = append([]connecthttp.Option{}, opts...)
	conn := connect.NewClient(connecthttp.NewTransport(hc, env.baseURL, opts...))
	return connectCaller{compatpbconnect.NewCompatServiceClient(conn), conn}
}

func (c connectCaller) Missing(ctx context.Context) error {
	spec := connect.Spec{
		StreamType: connect.StreamTypeUnary,
		Procedure:  "/" + compatpbconnect.CompatServiceName + "/" + missingMethod,
	}
	return c.conn.CallUnary(ctx, spec, &compatpb.Empty{}, &compatpb.Empty{})
}

// jsonCaller is what a hand-written JSON client of a ranger API does: POST
// proto-named JSON to /<Service>/<Method>, read a google.rpc.Status in JSON
// on failure, else fall back to the HTTP status.
type jsonCaller struct{ env clientEnv }

func (c *jsonCaller) Echo(ctx context.Context, in *compatpb.EchoRequest) (*compatpb.EchoResponse, error) {
	out := &compatpb.EchoResponse{}
	return out, c.call(ctx, "Echo", in, out)
}

func (c *jsonCaller) Fail(ctx context.Context, in *compatpb.FailRequest) (*compatpb.Empty, error) {
	out := &compatpb.Empty{}
	return out, c.call(ctx, "Fail", in, out)
}

func (c *jsonCaller) Nothing(ctx context.Context, in *compatpb.Empty) (*compatpb.Empty, error) {
	out := &compatpb.Empty{}
	return out, c.call(ctx, "Nothing", in, out)
}

func (c *jsonCaller) Missing(ctx context.Context) error {
	return c.call(ctx, missingMethod, &compatpb.Empty{}, &compatpb.Empty{})
}

func (c *jsonCaller) call(ctx context.Context, method string, in, out proto.Message) error {
	body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(in)
	if err != nil {
		return err
	}
	if len(in.ProtoReflect().GetUnknown()) > 0 {
		// A field this server's schema does not have, as a newer client sends.
		body = append(bytes.TrimSuffix(bytes.TrimSpace(body), []byte("}")), []byte(`,"not_a_field_yet":1}`)...)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.env.baseURL+"/CompatService/"+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for _, p := range c.env.plugins {
		for k, v := range p.GetHeader(body) {
			req.Header[k] = v
		}
	}
	resp, err := c.env.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(payload, out)
	}
	var st spb.Status
	if protojson.Unmarshal(payload, &st) == nil && st.GetCode() != 0 {
		return status.ErrorProto(&st)
	}
	return status.New(status.CodeFromHTTPStatus(resp.StatusCode), string(payload)).Err()
}

// recorder is the HTTP client under every client kind. It adds the probe
// headers and keeps the last response's header and body for the scenarios
// that check the wire.
type recorder struct {
	next   *http.Client
	inject http.Header

	mu       sync.Mutex
	lastHdr  http.Header
	lastBody []byte
}

func (r *recorder) Do(req *http.Request) (*http.Response, error) {
	for k, v := range r.inject {
		req.Header[k] = v
	}
	resp, err := r.next.Do(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	plain := body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		// Connect clients negotiate compression themselves, so the
		// transport leaves the body compressed.
		if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
			if b, err := io.ReadAll(zr); err == nil {
				plain = b
			}
		}
	}
	r.mu.Lock()
	r.lastHdr, r.lastBody = resp.Header.Clone(), plain
	r.mu.Unlock()
	return resp, nil
}

func (r *recorder) last() (http.Header, []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastHdr, r.lastBody
}

// ---------------------------------------------------------------------------
// Errors, as each kind of client sees them.
// ---------------------------------------------------------------------------

type errInfo struct {
	code    codes.Code
	message string
	retry   *errdetails.RetryInfo
}

func (e errInfo) String() string {
	return fmt.Sprintf("%s %q", e.code, truncate(e.message, 40))
}

func inspectError(err error) errInfo {
	var ce *connect.Error
	if errors.As(err, &ce) {
		info := errInfo{code: codes.Code(ce.Code()), message: ce.Message()}
		for _, d := range ce.Details() {
			if m, derr := connectproto.UnmarshalErrorDetail(d); derr == nil {
				if ri, ok := m.(*errdetails.RetryInfo); ok {
					info.retry = ri
				}
			}
		}
		return info
	}
	st, ok := status.FromError(err)
	if !ok {
		return errInfo{code: codes.Unknown, message: err.Error()}
	}
	info := errInfo{code: st.Code(), message: st.Message()}
	for _, d := range st.Details() {
		if ri, ok := d.(*errdetails.RetryInfo); ok {
			info.retry = ri
		}
	}
	return info
}

func TestMain(m *testing.M) {
	// ranger logs every 5xx it sends; the error-code scenarios send many.
	zerolog.SetGlobalLevel(zerolog.Disabled)
	os.Exit(m.Run())
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
