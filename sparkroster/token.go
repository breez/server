// Package sparkroster mints the tokens another Breez service needs to manage
// Breez's partner roster at Lightspark.
//
// The tokens are signed with the key that also signs the partner JWTs the SDK
// uses (auth.JWTHandler). Minting them here, rather than giving that service
// the key, means that:
//   - the key stays in one place, so there is one copy to protect and replace
//   - the service can't choose what a token allows: every claim is set here
//   - if the service is compromised, it's enough to change the shared secret.
//     Tokens already handed out expire within TokenTTL, and the key, which the
//     SDK depends on, doesn't have to be replaced
//
// It doesn't make a token harmless: a roster token covers all of Breez's
// partners, so the service using it has to keep them apart, and whoever has
// the shared secret can get tokens until it's changed.
package sparkroster

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// TokenTTL is how long a token is valid. Lightspark sets no maximum, so this
// is the only limit.
const TokenTTL = 5 * time.Minute

type tokenResponse struct {
	Token string `json:"token"`
	// ExpiresIn is in seconds, so it doesn't depend on the caller's clock
	ExpiresIn int `json:"expires_in"`
}

// TokenHandler returns a new roster token to callers that send the shared
// secret as a bearer token. Without a secret configured it's disabled.
// The token must never be logged.
func TokenHandler(issuer, keyPEM, secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if secret == "" {
			http.NotFound(w, r)
			return
		}
		given, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(given), []byte(secret)) != 1 {
			log.Printf("sparkroster.TokenHandler: unauthorized request from X-Forwarded-For: %s", r.Header.Get("X-Forwarded-For"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		privateKey, err := jwt.ParseECPrivateKeyFromPEM([]byte(keyPEM))
		if err != nil {
			log.Printf("sparkroster.TokenHandler: jwt.ParseECPrivateKeyFromPEM error: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		now := time.Now()
		signed, err := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
			"iss": issuer,
			// Required, but not a partner: partner JWTs have "<name> [<serial>]"
			"sub": "breez-partner-portal",
			"aud": []string{"spark-ssp"},
			// A space-separated string: Lightspark reads an array as no scopes
			"scope": "partner:terms:read partner:terms:write partner:earnings:read",
			"iat":   now.Unix(),
			"exp":   now.Add(TokenTTL).Unix(),
		}).SignedString(privateKey)
		if err != nil {
			log.Printf("sparkroster.TokenHandler: token.SignedString error: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		log.Printf("sparkroster.TokenHandler: sent a token to X-Forwarded-For: %s", r.Header.Get("X-Forwarded-For"))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(tokenResponse{Token: signed, ExpiresIn: int(TokenTTL.Seconds())})
	}
}
