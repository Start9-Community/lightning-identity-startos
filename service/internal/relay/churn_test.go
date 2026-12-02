package relay

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"
)

// The traffic of a wallet relay, at speed: connections opening and closing
// subscriptions, and connecting and disconnecting, while events are
// broadcast from another. It exercises the two races fixed in the copies in
// third_party (khatru's subscription list, go-nostr's connection close),
// and is meant for `go test -race`, which fails it against the released
// libraries; without the detector it only shows nothing panics.
func TestRelayLibrariesUnderChurn(t *testing.T) {
	if testing.Short() {
		t.Skip("stress")
	}
	rl := khatru.NewRelay()
	srv := httptest.NewServer(rl)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for c := 0; c < 6; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			for ctx.Err() == nil {
				r, err := nostr.RelayConnect(ctx, url)
				if err != nil {
					return
				}
				for i := 0; i < 20 && ctx.Err() == nil; i++ {
					sub, err := r.Subscribe(ctx, nostr.Filters{{Kinds: []int{20000 + (c+i)%4}}})
					if err != nil {
						break
					}
					time.Sleep(time.Millisecond)
					sub.Unsub()
				}
				r.Close()
			}
		}(c)
	}

	pub, err := nostr.RelayConnect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	sk := nostr.GeneratePrivateKey()
	for i := 0; ctx.Err() == nil; i++ {
		ev := nostr.Event{Kind: 20000 + i%4, CreatedAt: nostr.Now(), Content: "churn"}
		if err := ev.Sign(sk); err != nil {
			t.Fatal(err)
		}
		_ = pub.Publish(ctx, ev)
	}
	pub.Close()
	wg.Wait()
}
