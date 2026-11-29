package e2e

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip44"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/core"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/nwc"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// A wallet request is a signed instruction, and the signature never goes
// stale: whoever holds a copy of the event (every relay it passed through)
// can deliver it again. These tests hand the service the same request more
// than once, and requests with timestamps a relay should not have sent, and
// count how many times the request was actually run.

// TestRequestRunsOnce: a request runs the first time it arrives and never
// again — not when the relay repeats it, and not after core has restarted
// and forgotten everything it held in memory.
func TestRequestRunsOnce(t *testing.T) {
	r := newSendingRig(t, 1_000_000, 10_000_000)
	clientSK := nostr.GeneratePrivateKey()
	clientPK, _ := nostr.GetPublicKey(clientSK)
	conn := &store.Connection{ID: "c-replay", IdentityID: r.alice.ID, Label: "replayed", ClientPubkey: clientPK, Methods: nwc.AllMethods(), CreatedAt: time.Now()}
	if err := r.svc.Store().PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	ck, _ := nip44.GenerateConversationKey(r.alice.NWCPubkey, clientSK)
	request := func(desc string, createdAt time.Time) *nostr.Event {
		body, _ := json.Marshal(map[string]any{"method": "make_invoice", "params": map[string]any{"amount": 21000, "description": desc}})
		enc, _ := nip44.Encrypt(string(body), ck)
		ev := &nostr.Event{Kind: nwc.KindRequest, CreatedAt: nostr.Timestamp(createdAt.Unix()), Content: enc, Tags: nostr.Tags{{"p", r.alice.NWCPubkey}, {"encryption", "nip44_v2"}}}
		if err := ev.Sign(clientSK); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	// How many times a request was run: each run leaves one invoice with
	// the request's description.
	ran := func(desc string) int {
		invs, err := r.svc.Store().ListInvoices(r.alice.ID, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, inv := range invs {
			if inv.Description == desc {
				n++
			}
		}
		return n
	}

	// The ordinary case, then the same event again, as a relay that kept
	// it would deliver it.
	now := request("now", time.Now())
	// The same request under ids that are not its own: the signature still
	// verifies, because it does not cover the id. Each copy would be a new
	// request to anything that goes by the id without checking it.
	forged := *now
	forged.ID = strings.Repeat("00", 32)
	r.nwc.HandleForTest(r.ctx, &forged, "")
	if n := ran("now"); n != 0 {
		t.Fatalf("a request with a forged id was run %d times, want 0", n)
	}
	r.nwc.HandleForTest(r.ctx, now, "")
	if n := ran("now"); n != 1 {
		t.Fatalf("a fresh request was run %d times, want 1", n)
	}
	r.nwc.HandleForTest(r.ctx, now, "")
	r.nwc.HandleForTest(r.ctx, now, "")
	for _, id := range []string{strings.Repeat("11", 32), strings.Repeat("22", 32), ""} {
		forged.ID = id
		r.nwc.HandleForTest(r.ctx, &forged, "")
	}
	if n := ran("now"); n != 1 {
		t.Fatalf("a repeated request was run %d times, want 1", n)
	}

	// A false id must not be remembered either. Here a copy of the request
	// above arrives claiming the id of one the relay has not delivered
	// yet; if that id went into the list of requests already seen, the
	// real one would be dropped when it came.
	next := request("next", time.Now())
	poison := *now
	poison.ID = next.ID
	r.nwc.ReceiveForTest(r.ctx, &poison, "")
	r.nwc.ReceiveForTest(r.ctx, next, "")
	waitFor(t, "a request whose id a forged copy had claimed first", 5*time.Second, func() bool { return ran("next") == 1 })
	if n := ran("now"); n != 1 {
		t.Fatalf("the forged copy ran the request again (%d times)", n)
	}

	// Timestamps outside the window: an old request (the replay a relay
	// can make any time it likes) and one from a clock far ahead (which,
	// if run, could be replayed until that time came round).
	for desc, at := range map[string]time.Time{
		"old":    time.Now().Add(-nwc.RequestWindow - time.Minute),
		"future": time.Now().Add(nwc.RequestWindow + time.Minute),
		// Inside the window, but from before this NWC service started:
		// the process before this one may have answered it.
		"before-start": time.Now().Add(-nwc.RequestWindow / 2),
	} {
		r.nwc.HandleForTest(r.ctx, request(desc, at), "")
		if n := ran(desc); n != 0 {
			t.Fatalf("a request dated %s (%q) was run %d times, want 0", at.UTC().Format(time.RFC3339), desc, n)
		}
	}

	// The restart. A wallet whose clock runs a little ahead dates its
	// request after the moment the next core process starts, so neither
	// the window nor "from before this service started" rules a replay
	// out. Only the record on disk does.
	ahead := request("ahead", time.Now().Add(nwc.RequestWindow/2))
	r.nwc.HandleForTest(r.ctx, ahead, "")
	if n := ran("ahead"); n != 1 {
		t.Fatalf("a request dated a minute ahead was run %d times, want 1 (a wallet's clock may be a little fast)", n)
	}
	// A real restart: the database is closed and opened again, so only
	// what was written to it survives.
	r.svc.Close()
	reopened, err := core.New(r.svc.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	r.svc = reopened
	restarted := nwc.New(reopened, slog.New(slog.NewTextHandler(io.Discard, nil)))
	restarted.HandleForTest(r.ctx, ahead, "")
	forged = *ahead
	for _, id := range []string{strings.Repeat("33", 32), strings.Repeat("44", 32)} {
		forged.ID = id
		restarted.HandleForTest(r.ctx, &forged, "")
	}
	if n := ran("ahead"); n != 1 {
		t.Fatalf("after a restart a replayed request was run again (%d times)", n)
	}
	// And the restarted service is not simply deaf.
	restarted.HandleForTest(r.ctx, request("after-restart", time.Now()), "")
	if n := ran("after-restart"); n != 1 {
		t.Fatalf("a fresh request after the restart was run %d times, want 1", n)
	}
}
