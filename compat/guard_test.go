// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package compat_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"go.mondoo.com/ranger-rpc"
	"go.mondoo.com/ranger-rpc/codes"
	"go.mondoo.com/ranger-rpc/compat/compatpb"
	"go.mondoo.com/ranger-rpc/compat/compatpb/compatpbconnect"
	helloworld "go.mondoo.com/ranger-rpc/examples/rangerguard"
	"go.mondoo.com/ranger-rpc/plugins/authentication"
	"go.mondoo.com/ranger-rpc/plugins/authentication/cert"
	"go.mondoo.com/ranger-rpc/plugins/authentication/defaultuser"
	"go.mondoo.com/ranger-rpc/plugins/authentication/statictoken"
	"go.mondoo.com/ranger-rpc/plugins/authorization"
	"go.mondoo.com/ranger-rpc/plugins/authorization/always"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard/user"
	"go.mondoo.com/ranger-rpc/plugins/scope"
	"go.mondoo.com/ranger-rpc/rangerconnect"
	"google.golang.org/protobuf/proto"
)

// guardServers are the servers a rangerguard module has to work with: the
// ranger server, the bridge, and the switch on either engine.
func guardServers(t *testing.T) map[string]http.Handler {
	t.Helper()
	bridge := func(opts ...rangerconnect.Option) http.Handler {
		srv := rangerconnect.NewServer()
		compatpbconnect.RegisterCompatServiceHandler(srv, service{})
		h, err := rangerconnect.NewHandler(srv, opts...)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	legacy := compatpb.NewCompatServiceServer(service{})
	return map[string]http.Handler{
		"ranger":         legacy,
		"bridge":         bridge(),
		"switch-ranger":  bridge(rangerconnect.WithLegacy(legacy, rangerconnect.Fixed(rangerconnect.EngineRanger))),
		"switch-connect": bridge(rangerconnect.WithLegacy(legacy, rangerconnect.Fixed(rangerconnect.EngineConnect))),
	}
}

// startGuarded serves h under /api/ behind rangerguard with opts, as
// startServer does with the certificate authenticator.
func startGuarded(t *testing.T, h http.Handler, opts rangerguard.Options) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/", http.StripPrefix("/api", h))
	srv := httptest.NewUnstartedServer(rangerguard.New(opts, mux))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func certAuthenticator(t *testing.T) authentication.Authenticator {
	t.Helper()
	ks := helloworld.NewKeystore()
	if err := ks.Load(certFile); err != nil {
		t.Fatal(err)
	}
	return cert.New(cert.Config{KeyStore: ks})
}

// hook is a rangerguard hook.
type hook struct {
	run func(context.Context, user.User, *http.Request) (context.Context, error)
}

func (hook) Name() string { return "test hook" }
func (h hook) Run(ctx context.Context, u user.User, r *http.Request) (context.Context, error) {
	return h.run(ctx, u, r)
}

// plainComparer compares the token with the hash of "s3cr3t" without
// bcrypt, which takes seconds under the race detector. The authenticator is
// otherwise the real one.
type plainComparer struct{}

func (plainComparer) CheckPasswordHash(password, _ string) bool { return password == "s3cr3t" }

// pathAuthorizer allows only the paths it lists, as authorizers that decide
// by URL do.
type pathAuthorizer []string

func (pathAuthorizer) Name() string { return "path allow-list" }
func (p pathAuthorizer) Authorize(a authorization.AuthorizationFacts) (authorization.Decision, string, error) {
	if slices.Contains(p, a.GetPath()) && a.GetAction() == http.MethodPost {
		return authorization.DecisionAllow, "", nil
	}
	return authorization.DecisionDeny, "", nil
}

// onRangerPath reports whether a client kind calls the ranger paths.
func onRangerPath(client string) bool {
	return client == "ranger" || client == "ranger-json" || client == "connect+wire"
}

// TestRangerguardModules runs every rangerguard module, and every ranger
// client plugin, in front of every server, for every client: what a module
// decides, and what it tells the handler, must not depend on the engine.
func TestRangerguardModules(t *testing.T) {
	allow := []authorization.Authorizor{always.Allow()}
	staticToken := func() authentication.Authenticator {
		return statictoken.New("s3cr3t", statictoken.WithUser("tokenuser", "Token User", "token@example.com"),
			statictoken.WithBcryptCost(9), statictoken.WithComparer(plainComparer{}))
	}
	type outcome struct {
		code    codes.Code
		subject string
		headers map[string]string
	}
	for _, tc := range []struct {
		name    string
		opts    rangerguard.Options
		plugins func(t *testing.T) []ranger.ClientPlugin
		headers []string
		want    func(client string) outcome
	}{
		{
			name:    "cert signed",
			opts:    rangerguard.Options{Authenticators: []authentication.Authenticator{certAuthenticator(t)}, Authorizors: allow},
			plugins: certPlugin,
			want:    func(string) outcome { return outcome{subject: certSubject} },
		},
		{
			name: "cert unsigned",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{certAuthenticator(t)}, Authorizors: allow},
			want: func(string) outcome { return outcome{code: codes.Unauthenticated} },
		},
		{
			name: "statictoken",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{staticToken()}, Authorizors: allow},
			plugins: func(*testing.T) []ranger.ClientPlugin {
				return []ranger.ClientPlugin{statictoken.NewRangerPlugin("s3cr3t")}
			},
			want: func(string) outcome { return outcome{subject: "tokenuser"} },
		},
		{
			name: "statictoken wrong",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{staticToken()}, Authorizors: allow},
			plugins: func(*testing.T) []ranger.ClientPlugin {
				return []ranger.ClientPlugin{statictoken.NewRangerPlugin("wrong")}
			},
			want: func(string) outcome { return outcome{code: codes.Unauthenticated} },
		},
		{
			name: "anonymous",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{defaultuser.Anonymous()}, Authorizors: allow},
			want: func(string) outcome { return outcome{subject: "anonymous"} },
		},
		{
			name: "authenticator chain",
			opts: rangerguard.Options{
				Authenticators: []authentication.Authenticator{certAuthenticator(t), staticToken(), defaultuser.Anonymous()},
				Authorizors:    allow,
			},
			plugins: func(*testing.T) []ranger.ClientPlugin {
				return []ranger.ClientPlugin{statictoken.NewRangerPlugin("s3cr3t")}
			},
			want: func(string) outcome { return outcome{subject: "tokenuser"} },
		},
		{
			name: "deny",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{defaultuser.Anonymous()}, Authorizors: []authorization.Authorizor{always.Deny()}},
			want: func(string) outcome { return outcome{code: codes.PermissionDenied} },
		},
		{
			name: "no authorizer",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{defaultuser.Anonymous()}},
			want: func(string) outcome { return outcome{code: codes.PermissionDenied} },
		},
		{
			// An allow-list of ranger paths does not know the Connect paths:
			// it fails closed for them.
			name: "path authorizer",
			opts: rangerguard.Options{
				Authenticators: []authentication.Authenticator{defaultuser.Anonymous()},
				Authorizors:    []authorization.Authorizor{pathAuthorizer{"/api/CompatService/Echo"}},
			},
			want: func(client string) outcome {
				if onRangerPath(client) {
					return outcome{subject: "anonymous"}
				}
				return outcome{code: codes.PermissionDenied}
			},
		},
		{
			name: "hook sets the user",
			opts: rangerguard.Options{
				Authenticators: []authentication.Authenticator{defaultuser.Anonymous()},
				Authorizors:    allow,
				Hooks: []rangerguard.Hook{hook{func(ctx context.Context, _ user.User, _ *http.Request) (context.Context, error) {
					return rangerguard.NewUserContext(ctx, &user.UserInfo{Subject: "hooked"}), nil
				}}},
			},
			want: func(string) outcome { return outcome{subject: "hooked"} },
		},
		{
			name: "hook fails",
			opts: rangerguard.Options{
				Authenticators: []authentication.Authenticator{defaultuser.Anonymous()},
				Authorizors:    allow,
				Hooks: []rangerguard.Hook{hook{func(context.Context, user.User, *http.Request) (context.Context, error) {
					return nil, errors.New("org suspended")
				}}},
			},
			want: func(string) outcome { return outcome{code: codes.Unauthenticated} },
		},
		{
			name: "scope plugins",
			opts: rangerguard.Options{Authenticators: []authentication.Authenticator{defaultuser.Anonymous()}, Authorizors: allow},
			plugins: func(*testing.T) []ranger.ClientPlugin {
				return []ranger.ClientPlugin{
					scope.NewRequestIDRangerPlugin(scope.WithUuid("req-1")),
					scope.NewCustomHeaderRangerPlugin(http.Header{"X-Info": {scope.XInfoHeader(map[string]string{"cnspec": "12.0.0"})}}),
				}
			},
			headers: []string{scope.XRequestID, "X-Info"},
			want: func(string) outcome {
				return outcome{subject: "anonymous", headers: map[string]string{scope.XRequestID: "req-1", "X-Info": "cnspec/12.0.0"}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, h := range guardServers(t) {
				ts := startGuarded(t, h, tc.opts)
				for _, ck := range clientKinds {
					if name == "ranger" && !onRangerPath(ck.name) {
						continue // the ranger server has no Connect paths
					}
					t.Run(name+"/"+ck.name, func(t *testing.T) {
						var plugins []ranger.ClientPlugin
						if tc.plugins != nil {
							plugins = tc.plugins(t)
						}
						c := ck.build(clientEnv{baseURL: ts.URL + "/api", http: &recorder{next: ts.Client()}, plugins: plugins})
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						defer cancel()
						resp, err := c.Echo(ctx, &compatpb.EchoRequest{Text: "hi", EchoHeaders: tc.headers})
						var got outcome
						if err != nil {
							got.code = inspectError(err).code
						} else {
							got.subject = resp.GetSubject()
							if len(resp.GetHeaders()) > 0 {
								got.headers = resp.GetHeaders()
							}
						}
						want := tc.want(ck.name)
						if got.code != want.code || got.subject != want.subject || !maps.Equal(got.headers, want.headers) {
							t.Errorf("got %+v (err %v), want %+v", got, err, want)
						}
					})
				}
			}
		})
	}
}

// TestRangerguardSignedBody checks that the certificate authenticator's
// signature over the body binds the message on every path and server: a
// token signed for one body does not let another through, and a Connect GET,
// whose message is in the URL, is refused.
func TestRangerguardSignedBody(t *testing.T) {
	signer := certPlugin(t)[0]
	signed := mustMarshal(t, &compatpb.EchoRequest{Text: "signed"})
	other := mustMarshal(t, &compatpb.EchoRequest{Text: "other"})
	opts := rangerguard.Options{Authenticators: []authentication.Authenticator{certAuthenticator(t)}, Authorizors: []authorization.Authorizor{always.Allow()}}
	connectPath := "/api/" + compatpbconnect.CompatServiceName + "/Echo"

	for name, h := range guardServers(t) {
		ts := startGuarded(t, h, opts)
		send := func(method, path string, token []byte, body []byte) int {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range signer.GetHeader(token) {
				req.Header[k] = v
			}
			req.Header.Set("Content-Type", "application/proto")
			if path == "/api/CompatService/Echo" {
				req.Header.Set("Content-Type", "application/protobuf")
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		paths := []string{"/api/CompatService/Echo"}
		if name != "ranger" {
			paths = append(paths, connectPath)
		}
		for _, path := range paths {
			if got := send(http.MethodPost, path, signed, signed); got != http.StatusOK {
				t.Errorf("%s %s signed: HTTP %d, want 200", name, path, got)
			}
			if got := send(http.MethodPost, path, signed, other); got != http.StatusUnauthorized {
				t.Errorf("%s %s other body: HTTP %d, want 401", name, path, got)
			}
		}
		if name == "ranger" {
			continue
		}
		// A token for an empty body, with the message in the query.
		get := connectPath + `?encoding=json&message={"text":"unsigned"}`
		if got := send(http.MethodGet, get, nil, nil); got != http.StatusMethodNotAllowed {
			t.Errorf("%s Connect GET: HTTP %d, want 405", name, got)
		}
	}
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
