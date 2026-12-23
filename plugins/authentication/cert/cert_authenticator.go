// Copyright Mondoo, Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package cert

import (
	"bytes"
	"crypto/subtle"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/cockroachdb/errors"
	jose "github.com/go-jose/go-jose/v4"
	jwt "github.com/go-jose/go-jose/v4/jwt"
	"github.com/rs/zerolog/log"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard/crypto"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard/header"
	"go.mondoo.com/ranger-rpc/plugins/rangerguard/user"
)

// KeyStore returns the certificate that verifies tokens signed with a key id.
//
// The key id is the identity the caller signs in as, and it comes from the
// token before anything is verified. Get must match it exactly and return an
// error for an id it does not know. A store that ignores or normalizes the id
// lets the owner of one key sign in under another id.
type KeyStore interface {
	Get(keyid string) (*x509.Certificate, error)
}

type Config struct {
	KeyStore KeyStore
	Expected jwt.Expected
	// AllowSubjectMismatch accepts tokens whose subject (`sub`) differs from the
	// key id (`kid`). By default they are rejected.
	//
	// The caller signs its own token, so with this set the owner of any key in
	// the KeyStore can sign in as any subject. Only set it when every key owner
	// is trusted to do that.
	AllowSubjectMismatch bool
}

func New(cfg Config) *certificateAuthenticator {
	return &certificateAuthenticator{
		ks: cfg.KeyStore,
		verifier: &CertJWTVerifier{
			Ks:                   cfg.KeyStore,
			Expected:             cfg.Expected,
			AllowSubjectMismatch: cfg.AllowSubjectMismatch,
		},
	}
}

type certificateAuthenticator struct {
	ks       KeyStore
	verifier *CertJWTVerifier
}

func (ca *certificateAuthenticator) Name() string {
	return "Certificate Authenticator"
}

func (ca *certificateAuthenticator) Verify(r *http.Request) (user.User, bool, error) {
	verifier := ca.verifier
	payload := ca.readBody(r)
	hash := crypto.HashPayload(payload)

	bearerToken, err := header.ExtractToken(r)
	if err != nil {
		return nil, false, err
	}

	// abort checking if the bearer token is empty
	if len(bearerToken) == 0 {
		return nil, false, nil
	}

	var c user.Claims
	err = verifier.Validate(bearerToken, &c)
	if err != nil {
		// log.Debug().Err(err).Str("component", "guard").Msg("validate token")
		return nil, false, err
	}

	// hash from jwt claim
	// NOTE: at this point we make content signing optional to experiment with the public api
	// Unfortunately there is no easy standard that it implemented in all API tooling
	identical := true
	var chash string
	if c.HasClaim("chash") {
		err = c.UnmarshalClaim("chash", &chash)
		if err != nil {
			log.Debug().Err(err).Str("component", "guard").Msg("could not extract content hash")
			return nil, false, err
		}

		// hash from serialized content
		shash := fmt.Sprintf("%x", hash)

		identical = subtle.ConstantTimeCompare([]byte(shash), []byte(chash)) == 1
		if !identical {
			log.Debug().Str("component", "guard").Str("hash generated", shash).Str("hash encoded", chash).Msg("hash do not match")
		}
	}

	ui, err := user.ParseClaims(&c)
	if err != nil {
		return nil, false, err
	}

	return ui, identical, nil
}

func (ca *certificateAuthenticator) readBody(request *http.Request) []byte {
	if request.Body == nil {
		return []byte{}
	}
	payload, _ := io.ReadAll(request.Body)
	request.Body = io.NopCloser(bytes.NewReader(payload))
	return payload
}

type CertJWTVerifier struct {
	Ks       KeyStore
	Expected jwt.Expected
	// See Config.AllowSubjectMismatch.
	AllowSubjectMismatch bool
}

func (v *CertJWTVerifier) Validate(rawToken string, dest *user.Claims) error {
	tok, err := jwt.ParseSigned(rawToken, []jose.SignatureAlgorithm{jose.ES384})
	if err != nil {
		return err
	}

	// determine the public key to verify a bearer token
	if len(tok.Headers) != 1 {
		return errors.New("multiple headers not supported")
	}

	certificate, err := v.Ks.Get(tok.Headers[0].KeyID)
	if err != nil {
		return errors.Wrap(err, "invalid keyid in jwt")
	}

	// verify the signing algo
	if len(tok.Headers) == 0 || tok.Headers[0].Algorithm != "ES384" {
		return errors.New("unsupported signature algorithm token, only ES384 is supported")
	}

	// check that the token is valid
	out := jwt.Claims{}
	pk, err := crypto.PublicKeyFromCert(certificate)
	if err != nil {
		return err
	}
	if err := tok.Claims(pk, &out); err != nil {
		return err
	}

	expected := v.Expected
	expected.Time = time.Now()
	err = out.Validate(expected)
	if err != nil {
		return err
	}

	// The key id selects the certificate that verifies the signature, the subject
	// is the identity that the caller gets. The caller chooses both, so without
	// this check the owner of any valid key can sign in as anybody.
	if !v.AllowSubjectMismatch && out.Subject != tok.Headers[0].KeyID {
		return errors.New("token subject does not match the key id")
	}

	// parse claims into user struct
	if err := tok.Claims(pk, dest); err != nil {
		return err
	}

	return nil
}
