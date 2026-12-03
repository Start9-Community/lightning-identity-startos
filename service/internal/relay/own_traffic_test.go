package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
)

// ownRelay is this service's relay with one identity in its document, and
// the secret of that identity's wallet key.
func ownRelay(t *testing.T) (url, walletSK string) {
	t.Helper()
	dir := t.TempDir()
	walletSK = nostr.GeneratePrivateKey()
	walletPK, _ := nostr.GetPublicKey(walletSK)
	doc := identity.Doc{Domains: []string{"pay.example"}, Identities: []identity.Entry{{Name: "alice", Domain: "pay.example", BaseURL: "https://pay.example", NWCPubkey: walletPK}}}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(dir, identity.FileName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(filepath.Join(dir, "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(New(Options{Identities: identity.NewWatcher(dir), Store: st}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), walletSK
}

// Core publishes every wallet reply, notification and zap receipt to this
// relay over loopback. The relay's per-address limits are for strangers:
// core's own traffic must not run into them, or a busy minute (an app that
// polls, a burst of zaps with notifications) loses replies.
func TestCoreIsNotRateLimitedByItsOwnRelay(t *testing.T) {
	url, sk := ownRelay(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := nostr.RelayConnect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Someone has to be listening, or an ephemeral event is refused.
	if _, err := r.Subscribe(ctx, nostr.Filters{{Kinds: []int{KindNWCResponse}}}); err != nil {
		t.Fatal(err)
	}
	refused := 0
	var why string
	for i := 0; i < 150; i++ {
		ev := nostr.Event{Kind: KindNWCResponse, CreatedAt: nostr.Now(), Content: "reply", Tags: nostr.Tags{{"n", string(rune('a' + i%26))}, {"i", time.Now().String()}}}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		if err := r.Publish(ctx, ev); err != nil {
			refused++
			why = err.Error()
		}
	}
	if refused > 0 {
		t.Fatalf("%d of 150 of core's own events were refused: %s", refused, why)
	}
}

// The exemption is for this container only. A request the OS proxy passed
// on carries X-Forwarded-For, and is limited as before whatever key signed
// its events.
func TestAClientIsStillRateLimitedByTheRelay(t *testing.T) {
	url, sk := ownRelay(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r := nostr.NewRelay(ctx, url, nostr.WithRequestHeader(http.Header{"X-Forwarded-For": {"203.0.113.9"}}))
	if err := r.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Subscribe(ctx, nostr.Filters{{Kinds: []int{KindNWCResponse}}}); err != nil {
		t.Fatal(err)
	}
	refused := 0
	for i := 0; i < 150; i++ {
		ev := nostr.Event{Kind: KindNWCResponse, CreatedAt: nostr.Now(), Content: "reply", Tags: nostr.Tags{{"i", time.Now().String()}}}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		if err := r.Publish(ctx, ev); err != nil && strings.Contains(err.Error(), "rate-limited") {
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("150 events in a burst from one outside address were all accepted")
	}
}
