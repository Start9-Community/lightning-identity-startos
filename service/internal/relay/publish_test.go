package relay

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fiatjaf/khatru"
	"github.com/nbd-wtf/go-nostr"
)

func TestPublishRequiresRelayAcknowledgment(t *testing.T) {
	received, release := make(chan struct{}), make(chan struct{})
	rl := khatru.NewRelay()
	rl.OnEphemeralEvent = append(rl.OnEphemeralEvent, func(_ context.Context, _ *nostr.Event) {
		close(received)
		<-release
	})
	srv := httptest.NewServer(rl)
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connectionCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	pub := nostr.NewRelay(connectionCtx, "ws"+strings.TrimPrefix(srv.URL, "http"))
	if err := pub.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	ev := nostr.Event{Kind: KindNWCResponse, CreatedAt: nostr.Now(), Content: "reply"}
	if err := ev.Sign(nostr.GeneratePrivateKey()); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- pub.Publish(ctx, ev) }()
	select {
	case <-received:
	case err := <-result:
		t.Fatalf("publish returned before the relay received the event: %v", err)
	case <-ctx.Done():
		t.Fatal("relay did not receive the event")
	}
	// The subscription's write queues behind the publish.
	if _, err := pub.Subscribe(ctx, nostr.Filters{{Kinds: []int{KindNWCResponse}}}); err != nil {
		t.Fatal(err)
	}
	disconnect()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("publish succeeded without relay acknowledgment")
		}
	case <-ctx.Done():
		t.Fatal("publish did not return after disconnect")
	}
}
