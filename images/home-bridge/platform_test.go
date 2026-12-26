// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// vouchingDir writes the two Secrets' files into one directory, as the
// chart projects them, and returns the directory and the key.
func vouchingDir(t *testing.T, tokenURL string, withKeyID bool) (string, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"VOUCHING_ISSUER":        "https://bridge.example/issuer",
		"VOUCHING_CLIENT_ID":     "vouching-home-bridge",
		"VOUCHING_CLIENT_SECRET": "s3cret\n",
		"VOUCHING_TOKEN_URL":     tokenURL,
		"VOUCHING_SIGNING_KEY":   string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	}
	if withKeyID {
		files["VOUCHING_KEY_ID"] = "key-7"
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, key
}

func TestTokensSignAStatementTheRealmCanVerify(t *testing.T) {
	var key *ecdsa.PrivateKey
	asked := 0
	var realm *httptest.Server
	realm = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/acme/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": "https://auth.acme.example/realms/acme"})
		case "/realms/acme/protocol/openid-connect/token":
			asked++
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" ||
				r.Form.Get("client_id") != "vouching-home-bridge" || r.Form.Get("client_secret") != "s3cret" {
				t.Errorf("form %v", r.Form)
			}
			if r.Form.Get("scope") == "home-refused" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"not linked"}`)
				return
			}
			parts := strings.Split(r.Form.Get("assertion"), ".")
			if len(parts) != 3 {
				t.Fatalf("assertion %q", r.Form.Get("assertion"))
			}
			dec := base64.RawURLEncoding
			var header map[string]string
			var claims map[string]any
			h, _ := dec.DecodeString(parts[0])
			c, _ := dec.DecodeString(parts[1])
			sig, _ := dec.DecodeString(parts[2])
			_ = json.Unmarshal(h, &header)
			_ = json.Unmarshal(c, &claims)
			if header["alg"] != "ES256" || header["typ"] != "JWT" || header["kid"] != "key-7" {
				t.Errorf("header %v", header)
			}
			if claims["iss"] != "https://bridge.example/issuer" || claims["sub"] != "ada" ||
				claims["aud"] != "https://auth.acme.example/realms/acme" || claims["jti"] == "" {
				t.Errorf("claims %v", claims)
			}
			if life := claims["exp"].(float64) - claims["iat"].(float64); life != 120 {
				t.Errorf("a statement of %v seconds", life)
			}
			digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			if len(sig) != 64 || !ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
				t.Errorf("the signature does not verify")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "token-of-ada", "expires_in": 300})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer realm.Close()
	dir, k := vouchingDir(t, realm.URL+"/realms/acme/protocol/openid-connect/token", true)
	key = k
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	tokens := &Tokens{Read: func() (Vouching, error) { return ReadVouching(dir) }, Client: realm.Client(), Now: func() time.Time { return now }}

	for i := 0; i < 2; i++ {
		token, err := tokens.For(context.Background(), "ada", "home-nextcloud")
		if err != nil || token != "token-of-ada" {
			t.Fatalf("token %q, %v", token, err)
		}
	}
	if asked != 1 {
		t.Fatalf("a token that is still good was asked for again (%d)", asked)
	}
	now = now.Add(5 * time.Minute)
	if _, err := tokens.For(context.Background(), "ada", "home-nextcloud"); err != nil || asked != 2 {
		t.Fatalf("a token that ran out was not asked for again: %d, %v", asked, err)
	}
	if _, err := tokens.For(context.Background(), "ada", "home-refused"); !errors.Is(err, ErrRefused) {
		t.Fatalf("a refusal came as %v", err)
	}
}

func TestVouchingFilesAreReadAndTheKeyNamedByItsThumbprint(t *testing.T) {
	dir, key := vouchingDir(t, "http://realm/token", false)
	v, err := ReadVouching(dir)
	if err != nil {
		t.Fatal(err)
	}
	if v.ClientSecret != "s3cret" || v.KeyID != thumbprint(&key.PublicKey) || len(v.KeyID) != 43 {
		t.Fatalf("%+v", v)
	}
	if err := os.Remove(filepath.Join(dir, "VOUCHING_SIGNING_KEY")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadVouching(dir); err == nil {
		t.Fatal("a client without its key was read")
	}
	if _, err := parseSigningKey([]byte("-----BEGIN RSA PRIVATE KEY-----\nAAAA\n-----END RSA PRIVATE KEY-----\n")); err == nil {
		t.Fatal("another kind of key was taken")
	}
}

// The thumbprint of the example key of RFC 7638 is for RSA; this checks the
// form for P-256 against a value computed by hand from RFC 7515 A.3's key.
func TestThumbprintForm(t *testing.T) {
	dec := base64.RawURLEncoding
	x, _ := dec.DecodeString("f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU")
	y, _ := dec.DecodeString("x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0")
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU","y":"x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0"}`))
	if got := thumbprint(pub); got != dec.EncodeToString(sum[:]) {
		t.Fatalf("thumbprint %q", got)
	}
}

func TestRegistrarListsAndUnlinks(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer the-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, `{"people":["ada","bob"]}`)
	}))
	defer srv.Close()
	reg := &Registrar{URL: srv.URL + "/", Key: "the-key", Tenant: "acme", Profile: "home-bridge-m365-ce", Client: srv.Client()}
	people, err := reg.People(context.Background())
	if err != nil || len(people) != 2 || people[0] != "ada" {
		t.Fatalf("%v %v", people, err)
	}
	if err := reg.Unlink(context.Background(), "ada"); err != nil {
		t.Fatal(err)
	}
	want(t, calls, []string{
		"GET /v1/tenants/acme/vouching/home-bridge-m365-ce/people",
		"DELETE /v1/tenants/acme/vouching/home-bridge-m365-ce/people/ada",
	})
	reg.Key = "wrong"
	if _, err := reg.People(context.Background()); err == nil {
		t.Fatal("a refusal was taken for a list")
	}
}

func TestLiaisonCredentialAndReport(t *testing.T) {
	var reported map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer the-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["connection"] != "home-bridge-m365-ce" {
			t.Errorf("body %v", body)
		}
		switch r.URL.Path {
		case "/api/v1/internal/credential":
			if body["person"] == "gone" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_, _ = io.WriteString(w, `{"credential":"outside-token","expires_at":1798275600,"scopes":["Files.Read Calendars.Read","offline_access"]}`)
		case "/api/v1/internal/report":
			reported = body
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	l := &Liaison{URL: srv.URL, Key: "the-key", Connection: "home-bridge-m365-ce", Client: srv.Client()}
	cred, err := l.Credential(context.Background(), "ada")
	if err != nil || cred.Token != "outside-token" || cred.Expires.Unix() != 1798275600 {
		t.Fatalf("%+v %v", cred, err)
	}
	want(t, cred.Scopes, []string{"Files.Read", "Calendars.Read", "offline_access"})
	if _, err := l.Credential(context.Background(), "gone"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("409 came as %v", err)
	}
	err = l.Report(context.Background(), "ada", []KindReport{{Name: "files", At: 5, OK: true, Items: 3}})
	if err != nil {
		t.Fatal(err)
	}
	kinds := reported["kinds"].([]any)
	first := kinds[0].(map[string]any)
	if reported["person"] != "ada" || first["name"] != "files" || first["ok"] != true || first["items"] != float64(3) || first["detail"] != "" || first["at"] != float64(5) {
		t.Fatalf("report %v", reported)
	}
}

func TestConfig(t *testing.T) {
	env := map[string]string{
		"DRIVER": "google", "TENANT_ID": "acme", "PROFILE": "home-bridge-google-ce", "CONNECTION": "home-bridge-google-ce",
		"REGISTRAR_URL": "http://registrar", "RIGHTS_CHECK_KEY": "k",
		"DATABASE_URL":   "postgresql+psycopg://u:p@db:5432/n?sslmode=require",
		"HOME_FILES_URL": "http://nextcloud:8080/remote.php/dav/", "HOME_FILES_SCOPE": "home-nextcloud-base-ce",
		"HOME_CALENDARS_URL": "http://nextcloud:8080/remote.php/dav/",
	}
	cfg, err := readConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Homes[Files].on() || cfg.Homes[Calendars].on() || cfg.Homes[Contacts].on() {
		t.Fatalf("homes %+v", cfg.Homes)
	}
	if cfg.Interval != 15*time.Minute || cfg.Listen != ":8080" || cfg.LiaisonURL != "http://liaison:8000" ||
		cfg.VouchingDir != "/var/run/gentian/vouching" || cfg.MaxFileBytes != 2<<30 ||
		cfg.DatabaseURL != "postgresql://u:p@db:5432/n?sslmode=require" {
		t.Fatalf("defaults %+v", cfg)
	}
	env["INTERVAL"] = "30s"
	if _, err := readConfig(func(k string) string { return env[k] }); err == nil {
		t.Fatal("an interval under a minute was taken")
	}
	env["INTERVAL"] = "1m"
	env["DRIVER"] = "dropbox"
	if _, err := readConfig(func(k string) string { return env[k] }); err == nil {
		t.Fatal("an unknown driver was taken")
	}
	env["DRIVER"] = "microsoft"
	delete(env, "RIGHTS_CHECK_KEY")
	if _, err := readConfig(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), "RIGHTS_CHECK_KEY") {
		t.Fatalf("a missing key: %v", err)
	}
}

func TestDefaultFolders(t *testing.T) {
	if newDriver("microsoft").FilesFolder() != "OneDrive" || newDriver("google").FilesFolder() != "Google Drive" {
		t.Fatal("the default folders")
	}
}
