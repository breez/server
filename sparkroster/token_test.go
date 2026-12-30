package sparkroster

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func newKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func request(h http.Handler, authorization string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/spark-roster-token", nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestToken(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	key, keyPEM := newKey(t)
	w := request(TokenHandler("breez.test", keyPEM, "secret"), "Bearer secret")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp tokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(resp.Token, claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
		jwt.WithValidMethods([]string{"ES256"}), jwt.WithAudience("spark-ssp"), jwt.WithIssuer("breez.test"), jwt.WithExpirationRequired()); err != nil {
		t.Fatalf("invalid token: %v", err)
	}
	if claims["scope"] != "partner:terms:read partner:terms:write partner:earnings:read" || claims["sub"] != "breez-partner-portal" {
		t.Errorf("unexpected claims %v", claims)
	}
	exp, _ := claims.GetExpirationTime()
	if left := time.Until(exp.Time); left > TokenTTL || resp.ExpiresIn != 300 {
		t.Errorf("unexpected expiry: %v left, expires_in %d", left, resp.ExpiresIn)
	}
	if strings.Contains(logs.String(), resp.Token) || strings.Contains(logs.String(), "secret") {
		t.Errorf("the token or secret was logged: %s", logs.String())
	}
}

func TestTokenRefused(t *testing.T) {
	_, keyPEM := newKey(t)
	for _, authorization := range []string{"", "Bearer ", "Bearer wrong", "secret", "Basic secret"} {
		if w := request(TokenHandler("breez.test", keyPEM, "secret"), authorization); w.Code != http.StatusUnauthorized || w.Body.Len() != 0 {
			t.Errorf("%q: expected an empty 401, got %d %s", authorization, w.Code, w.Body)
		}
	}
	// An unset secret must not match an empty bearer token
	for _, authorization := range []string{"", "Bearer "} {
		if w := request(TokenHandler("breez.test", keyPEM, ""), authorization); w.Code != http.StatusNotFound {
			t.Errorf("%q without a secret configured: expected 404, got %d", authorization, w.Code)
		}
	}
	if w := request(TokenHandler("breez.test", "", "secret"), "Bearer secret"); w.Code != http.StatusInternalServerError {
		t.Errorf("without a key: expected 500, got %d", w.Code)
	}
}
