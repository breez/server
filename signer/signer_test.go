package signer

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/breez/server/breez"
)

// The auth package exits at init without a CA certificate, so run with any one:
// BREEZ_CA_CERT="$(openssl req -x509 -newkey rsa:2048 -nodes -keyout /dev/null -subj /CN=test 2>/dev/null)" go test ./signer/
func TestSignMoonPayURL(t *testing.T) {
	t.Setenv("MOONPAY_SECRET", "sk_test")
	query := "?apiKey=pk_test&baseCurrencyCode=usdc_sol&baseCurrencyAmount=25.00&refundWalletAddress=addr" +
		"&colorCode=%23055DEB&theme=light&redirectURL=https%3A%2F%2Fexample.com%2Fsold"

	for _, base := range []string{"https://buy.moonpay.io", "https://sell.moonpay.com"} {
		out, err := signMoonPayURL(context.Background(), &breez.SignUrlRequest{BaseUrl: base, QueryString: query, Ipv4: "203.0.113.7"})
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		signed, signature, ok := strings.Cut(out.FullUrl, "&signature=")
		if !ok || !strings.HasPrefix(signed, base+query+"&") {
			t.Fatalf("%s: unexpected URL %s", base, out.FullUrl)
		}
		// MoonPay checks the signature against the URL's query string, leading "?" included.
		u, err := url.Parse(signed)
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, []byte("sk_test"))
		mac.Write([]byte("?" + u.RawQuery))
		if want := url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil))); signature != want {
			t.Errorf("%s: signature %s, want %s", base, signature, want)
		}
	}

	for _, base := range []string{"https://example.com", "https://sell.moonpay.com.example.com", "https://sell.moonpay.com@example.com"} {
		if _, err := signMoonPayURL(context.Background(), &breez.SignUrlRequest{BaseUrl: base, QueryString: query}); err == nil {
			t.Errorf("signed a URL for %s", base)
		}
	}
}
