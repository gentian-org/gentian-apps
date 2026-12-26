/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The service vouches for people (requires.services.vouching): it signs a
// statement of a few minutes that names a person, and the tenant's realm
// answers with a token of that person for the one home the scope names. The
// statements are signed with the key the platform issued the service, whose
// public half the platform gave the realm, and the realm answers only for a
// person linked to the service.

// Vouching is what the platform tells the service about its client in the
// tenant's realm (the Secrets vouching-<profile> and vouching-key-<profile>).
type Vouching struct {
	Issuer       string            // VOUCHING_ISSUER: what the statements name as issuer
	Key          *ecdsa.PrivateKey // VOUCHING_SIGNING_KEY: what they are signed with
	KeyID        string            // VOUCHING_KEY_ID, or the key's RFC 7638 thumbprint
	ClientID     string            // VOUCHING_CLIENT_ID
	ClientSecret string            // VOUCHING_CLIENT_SECRET
	TokenURL     string            // VOUCHING_TOKEN_URL
}

// ReadVouching reads the Secrets mounted as files in dir, one per key. The
// platform keeps them current, and a mounted Secret follows it in place, so a
// value read when it is used is the value of now: a client secret or a key
// the platform makes again reaches the service without a restart.
func ReadVouching(dir string) (Vouching, error) {
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("%s is empty", name)
		}
		return v, nil
	}
	var v Vouching
	var err error
	for _, f := range []struct {
		name string
		to   *string
	}{
		{"VOUCHING_ISSUER", &v.Issuer}, {"VOUCHING_CLIENT_ID", &v.ClientID},
		{"VOUCHING_CLIENT_SECRET", &v.ClientSecret}, {"VOUCHING_TOKEN_URL", &v.TokenURL},
	} {
		if *f.to, err = read(f.name); err != nil {
			return Vouching{}, err
		}
	}
	signingKey, err := read("VOUCHING_SIGNING_KEY")
	if err != nil {
		return Vouching{}, err
	}
	if v.Key, err = parseSigningKey([]byte(signingKey)); err != nil {
		return Vouching{}, fmt.Errorf("VOUCHING_SIGNING_KEY: %w", err)
	}
	// The platform names the key; where it does not, the name is the key's
	// thumbprint, which is what the platform names it by.
	if v.KeyID, err = read("VOUCHING_KEY_ID"); err != nil {
		v.KeyID = thumbprint(&v.Key.PublicKey)
	}
	return v, nil
}

// parseSigningKey reads the key the platform issued: ECDSA on P-256, as
// PKCS #8 in PEM. Anything else is refused, so a value that is not the
// platform's is never signed with.
func parseSigningKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("not a PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("not a PKCS #8 key: %w", err)
	}
	private, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || private.Curve != elliptic.P256() {
		return nil, errors.New("not an ECDSA key on P-256")
	}
	return private, nil
}

// thumbprint is the key's name by RFC 7638: the hash of its public half as a
// JSON Web Key with the members in order.
func thumbprint(pub *ecdsa.PublicKey) string {
	x, y := make([]byte, 32), make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	enc := base64.RawURLEncoding
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + enc.EncodeToString(x) + `","y":"` + enc.EncodeToString(y) + `"}`))
	return enc.EncodeToString(sum[:])
}

// realmAddress is where the realm answers the service: the token address
// without the path Keycloak puts after the realm.
func (v Vouching) realmAddress() string {
	return strings.TrimSuffix(v.TokenURL, "/protocol/openid-connect/token")
}

// ErrRefused is the realm's refusal of a statement: the person is not
// linked to the service, the scope is not the service's client's, or the
// statement is not what the realm takes. Its reason follows it.
var ErrRefused = errors.New("the realm refused a token of this person for this scope")

// Tokens obtains a person's token for one scope, and keeps it until shortly
// before it runs out.
type Tokens struct {
	// Read is asked for the service's client each time a token is obtained
	// (ReadVouching).
	Read   func() (Vouching, error)
	Client *http.Client
	Now    func() time.Time

	mu    sync.Mutex
	cache map[string]cachedToken
	// issuer is the realm's issuer, which a statement names as its
	// audience; read once from the realm's discovery document.
	issuer string
}

type cachedToken struct {
	token   string
	expires time.Time
}

// statementLife is how long a statement is good for: long enough for one
// request, and no longer.
const statementLife = 2 * time.Minute

// tokenMargin is how long before it runs out a token is asked for again.
const tokenMargin = 30 * time.Second

// realmTimeout bounds one request to the realm.
const realmTimeout = 30 * time.Second

func (t *Tokens) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Tokens) client() *http.Client {
	if t.Client != nil {
		return t.Client
	}
	return http.DefaultClient
}

// For is the person's token for the scope.
func (t *Tokens) For(ctx context.Context, person, scope string) (string, error) {
	key := person + "\n" + scope
	t.mu.Lock()
	if c, ok := t.cache[key]; ok && t.now().Add(tokenMargin).Before(c.expires) {
		t.mu.Unlock()
		return c.token, nil
	}
	t.mu.Unlock()

	v, err := t.Read()
	if err != nil {
		return "", fmt.Errorf("the platform's settings for this service's client: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, realmTimeout)
	defer cancel()
	issuer, err := t.realmIssuer(ctx, v)
	if err != nil {
		return "", err
	}
	statement, err := t.statement(v, person, issuer)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":     {statement},
		"client_id":     {v.ClientID},
		"client_secret": {v.ClientSecret},
		"scope":         {scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("the realm could not be asked: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer)
	switch {
	case resp.StatusCode == http.StatusOK && answer.AccessToken != "":
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized:
		return "", fmt.Errorf("%w: %s %s", ErrRefused, answer.Error, answer.Description)
	default:
		return "", fmt.Errorf("the realm answered %d", resp.StatusCode)
	}
	t.mu.Lock()
	if t.cache == nil {
		t.cache = map[string]cachedToken{}
	}
	t.cache[key] = cachedToken{token: answer.AccessToken, expires: t.now().Add(time.Duration(answer.ExpiresIn) * time.Second)}
	t.mu.Unlock()
	return answer.AccessToken, nil
}

// realmIssuer is the realm's issuer as its discovery document names it. The
// realm answers the service at an address inside the cluster, but names
// itself by the address a browser reaches it at, and a statement must name
// that.
func (t *Tokens) realmIssuer(ctx context.Context, v Vouching) (string, error) {
	t.mu.Lock()
	issuer := t.issuer
	t.mu.Unlock()
	if issuer != "" {
		return issuer, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.realmAddress()+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	resp, err := t.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("the realm's discovery document could not be read: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var doc struct {
		Issuer string `json:"issuer"`
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the realm's discovery document answered %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil || doc.Issuer == "" {
		return "", fmt.Errorf("the realm's discovery document names no issuer")
	}
	t.mu.Lock()
	t.issuer = doc.Issuer
	t.mu.Unlock()
	return doc.Issuer, nil
}

// statement is a statement of the issuer naming the person, for the realm,
// signed ES256: a JSON Web Token whose signature is the two numbers of the
// ECDSA signature, 32 bytes each.
func (t *Tokens) statement(v Vouching, person, audience string) (string, error) {
	if v.Key == nil {
		return "", errors.New("the service has no signing key")
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	now := t.now()
	header, err := json.Marshal(map[string]string{"alg": "ES256", "kid": v.KeyID, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{
		"iss": v.Issuer,
		"sub": person,
		"aud": audience,
		"jti": hex.EncodeToString(id),
		"iat": now.Unix(),
		"exp": now.Add(statementLife).Unix(),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, v.Key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + enc.EncodeToString(sig), nil
}
