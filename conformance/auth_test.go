package conformance_test

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dursofabio/agent-daemon/arp"
	"github.com/dursofabio/agent-daemon/client"
)

// README §4: pairing with PKCE S256 (one-time code, no Authorization
// header), renewal, revocation and the 401 hook.
func TestPairingRenewRevoke(t *testing.T) {
	ctx := ctxT(t)
	h := newHarness(t)
	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	code := h.fb.NewPairingCodeS256(base64.RawURLEncoding.EncodeToString(sum[:]))

	var unauthorized atomic.Int32
	c := h.client(func(o *client.Options) {
		o.Token = ""
		o.OnUnauthorized = func(error) { unauthorized.Add(1) }
	})
	tok, err := c.PairExchange(ctx, arp.PairExchangeRequest{Code: code, CodeVerifier: verifier, DeviceName: "laptop"})
	if err != nil || !strings.HasPrefix(tok.Value, arp.DeviceTokenPrefix) || c.Token() != tok.Value {
		t.Fatalf("pair exchange: %+v %v", tok, err)
	}
	for _, r := range h.requests() {
		if r.Path == arp.PathPairExchange && r.Header.Get("Authorization") != "" {
			t.Fatal("pair/exchange must not carry a bearer token")
		}
	}
	// The code is single use.
	if _, err := c.PairExchange(ctx, arp.PairExchangeRequest{Code: code, CodeVerifier: verifier, DeviceName: "laptop"}); client.KindOf(err) != client.KindInvalidRequest {
		t.Fatalf("second use of the code: %v", err)
	}
	h.register(c)

	// Renewal: the server extends when fewer than 7 days remain.
	h.fb.SetDeviceTokenExpiry(tok.Value, h.clk.Now().Add(24*time.Hour))
	ren, err := c.RenewToken(ctx)
	if err != nil || !ren.ExpiresAt.After(h.clk.Now().Add(80*24*time.Hour)) || c.Token() != tok.Value {
		t.Fatalf("renew: %+v %v", ren, err)
	}

	if err := c.RevokeToken(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Heartbeat(ctx, arp.HeartbeatRequest{}); !client.IsUnauthorized(err) || problemCode(err) != arp.CodeTokenInvalid {
		t.Fatalf("after revoke: %v", err)
	}
	if unauthorized.Load() != 1 {
		t.Fatalf("OnUnauthorized called %d times", unauthorized.Load())
	}
}
