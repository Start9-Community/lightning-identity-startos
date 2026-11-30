package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/identity"
	"github.com/Start9-Community/lightning-identity-startos/service/internal/store"
)

// domainsCore is a core with no LND behind it, which is all the domain
// rules need. The same dir opens the same database again. legacy is what
// Set Primary Domain once stored, "" for an installation that never had it.
func domainsCore(t *testing.T, dir, legacy string, domains ...string) *Service {
	t.Helper()
	svc, err := New(Config{DataDir: filepath.Join(dir, "core"), CredentialsDir: filepath.Join(dir, "cred"), IdentitiesDir: filepath.Join(dir, "ids"),
		GuardSocket: filepath.Join(dir, "g.sock"), EdgeSocket: filepath.Join(dir, "e.sock"), LNDRestURL: "https://127.0.0.1:1", LNDCAFile: filepath.Join(dir, "missing.pem"),
		LegacyDomain: legacy, LocalRelayURL: "ws://127.0.0.1:8080/relay", Domains: domains,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func newOn(t *testing.T, s *Service, domain, name string) *store.Identity {
	t.Helper()
	id, err := s.NewIdentity(domain, name, name, "", false, 1000, 1_000_000, 0, nil, "")
	if err != nil {
		t.Fatalf("%s@%s: %v", name, domain, err)
	}
	return id
}

// refused creates an identity that must not be created, and returns why.
func refused(t *testing.T, s *Service, domain, name string) string {
	t.Helper()
	id, err := s.NewIdentity(domain, name, "", "", false, 1000, 1_000_000, 0, nil, "")
	if err == nil {
		t.Fatalf("an identity was created on %q: %s", domain, id.Address())
	}
	return err.Error()
}

func TestServedDomains(t *testing.T) {
	// As StartOS hands them over, in no particular order, and then some.
	s := domainsCore(t, t.TempDir(), "", "c.example", "https://b.example:8443/", "https://A.example", "https://a.example", "B.EXAMPLE", "not a domain", "https://../x", "")
	defer s.Close()
	if got := strings.Join(s.Domains(), " "); got != "a.example b.example c.example" {
		t.Fatalf("domains = %q", got)
	}
	for domain, want := range map[string][2]string{
		"a.example": {"https://a.example", "wss://a.example/relay"},
		"b.example": {"https://b.example:8443", "wss://b.example:8443/relay"}, // where it was said to be served, not a guess
		"c.example": {"https://c.example", "wss://c.example/relay"},
	} {
		if !s.ServesDomain(domain) {
			t.Errorf("%s is not served", domain)
		}
		if got := s.BaseURLOn(domain); got != want[0] {
			t.Errorf("base of %s = %q", domain, got)
		}
		if got := s.RelayOn(domain); got != want[1] {
			t.Errorf("relay on %s = %q", domain, got)
		}
		// The relay is one relay under each name, so core reaches every
		// one of them over loopback and never through the OS proxy.
		if got := s.DialRelays([]string{want[1]}); len(got) != 1 || got[0] != "ws://127.0.0.1:8080/relay" {
			t.Errorf("dialling the relay as %s: %v", want[1], got)
		}
	}
	if s.ServesDomain("d.example") || s.ServesDomain("") {
		t.Error("a domain nobody configured is served")
	}
	// A domain that is not this service's is someone else's relay.
	if got := s.DialRelays([]string{"wss://d.example/relay", "wss://relay.example"}); len(got) != 2 || got[0] != "wss://d.example/relay" {
		t.Errorf("a foreign relay was taken for our own: %v", got)
	}
	// All of the service's names are one relay: dialled once.
	if got := s.DialRelays([]string{"wss://a.example/relay", "wss://b.example:8443/relay", "wss://c.example/relay/"}); len(got) != 1 {
		t.Errorf("the embedded relay was dialled %d times: %v", len(got), got)
	}

	// No domain is a default, however many there are: an identity is put
	// on the domain that is named, and without one the answer says what to
	// do about it.
	if why := refused(t, s, "", "alice"); !strings.Contains(why, "choose the domain") {
		t.Errorf("no domain named, several served: %q", why)
	}
	one := domainsCore(t, t.TempDir(), "", "https://b.example")
	defer one.Close()
	if why := refused(t, one, "", "alice"); !strings.Contains(why, "choose the domain") {
		t.Errorf("no domain named, one served: %q", why)
	}
	newOn(t, one, "b.example", "alice")
	none := domainsCore(t, t.TempDir(), "")
	defer none.Close()
	if len(none.Domains()) != 0 {
		t.Errorf("domains of a service that has none: %v", none.Domains())
	}
	if why := refused(t, none, "", "alice"); !strings.Contains(why, "no public domain yet") {
		t.Errorf("no domain at all: %q", why)
	}
	// What Set Primary Domain once stored makes nothing served.
	old := domainsCore(t, t.TempDir(), "https://old.example", "https://b.example")
	defer old.Close()
	if old.ServesDomain("old.example") || strings.Join(old.Domains(), " ") != "b.example" {
		t.Errorf("the legacy domain is served: %v", old.Domains())
	}
	refused(t, old, "old.example", "alice")
}

// One domain per identity; the same name on another domain is a different
// identity with its own keys, relay address and place in the document.
func TestIdentitiesBelongToOneDomain(t *testing.T) {
	dir := t.TempDir()
	s := domainsCore(t, dir, "", "https://a.example", "https://b.example")
	defer s.Close()

	a := newOn(t, s, "a.example", "alice")
	b := newOn(t, s, "B.Example ", "alice") // as typed
	if a.ID == b.ID || a.ZapPubkey == b.ZapPubkey || a.NWCPubkey == b.NWCPubkey {
		t.Fatal("the two alices share an id or a key")
	}
	if a.Address() != "alice@a.example" || b.Address() != "alice@b.example" {
		t.Fatalf("addresses: %s, %s", a.Address(), b.Address())
	}
	if _, err := s.NewIdentity("a.example", "alice", "", "", false, 1000, 1_000_000, 0, nil, ""); !errors.Is(err, store.ErrNameTaken) {
		t.Errorf("a second alice@a.example: %v", err)
	}
	for _, bad := range []string{"c.example", "", "a.example/x", ".."} {
		refused(t, s, bad, "dave")
	}

	// Each connection string names the identity's own domain's relay.
	if got := s.NWCRelayFor(a); got != "wss://a.example/relay" {
		t.Errorf("alice@a.example NWC relay: %q", got)
	}
	if got := s.NWCRelayFor(b); got != "wss://b.example/relay" {
		t.Errorf("alice@b.example NWC relay: %q", got)
	}
	if !s.NWCOnOwnRelay(a) || !s.NWCOnOwnRelay(b) {
		t.Error("an identity without a relay of its own is not on the embedded one")
	}
	b.NWCRelay = "wss://b.example/relay" // naming the embedded relay is the same as not naming one
	if !s.NWCOnOwnRelay(b) {
		t.Error("the embedded relay under another of its names was taken for a foreign one")
	}
	b.NWCRelay = "wss://relay.example"
	if s.NWCOnOwnRelay(b) || s.NWCRelayFor(b) != "wss://relay.example" {
		t.Error("an identity's own relay was not honored")
	}
	b.NWCRelay = ""

	// The document edge reads: every domain, and each identity's own.
	raw, err := os.ReadFile(filepath.Join(dir, "ids", identity.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var doc identity.Doc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if strings.Join(doc.Domains, " ") != "a.example b.example" {
		t.Errorf("document domains: %v", doc.Domains)
	}
	// Nothing in it singles a domain out (the fields an old document had
	// for its one domain are read, never written).
	if doc.Domain != "" || doc.BaseURL != "" || doc.RelayURL != "" || strings.Contains(string(raw), `"relay_url"`) {
		t.Errorf("the document names a domain of its own: %q %q %q", doc.Domain, doc.BaseURL, doc.RelayURL)
	}
	ea, eb := doc.Find("a.example", "alice"), doc.Find("b.example", "alice")
	if ea == nil || eb == nil || ea.ZapPubkey != a.ZapPubkey || eb.ZapPubkey != b.ZapPubkey || ea.BaseURL != "https://a.example" || eb.BaseURL != "https://b.example" {
		t.Fatalf("document entries: %+v %+v", ea, eb)
	}

	// Moving an identity: to a served domain where the name is free.
	b.Domain = "a.example"
	if err := s.UpdateIdentity(b); !errors.Is(err, store.ErrNameTaken) {
		t.Errorf("a move onto alice@a.example: %v", err)
	}
	b.Domain = "c.example"
	if err := s.UpdateIdentity(b); err == nil {
		t.Error("an identity was moved to a domain that is not served")
	}
	if got, _ := s.Store().GetIdentity(b.ID); got.Domain != "b.example" {
		t.Errorf("a refused move changed the identity: %s", got.Address())
	}
	bob := newOn(t, s, "b.example", "bob")
	bob.Domain = "a.example"
	if err := s.UpdateIdentity(bob); err != nil {
		t.Fatalf("a move to a free address: %v", err)
	}
	if _, err := s.Store().GetIdentityByAddress("bob", "b.example"); !errors.Is(err, store.ErrNotFound) {
		t.Error("bob@b.example still resolves after the move")
	}
	if got, err := s.Store().GetIdentityByAddress("bob", "a.example"); err != nil || got.ID != bob.ID {
		t.Errorf("bob@a.example: %v %v", got, err)
	}
}

// A database from before identities had domains of their own: at the first
// start that knows which domain the service had, each identity is written
// down as being on it, and it stays there whatever happens to the domains.
func TestIdentitiesFromBeforeDomainsStayWhereTheyWere(t *testing.T) {
	// Written the way the old code wrote it: no domain, and the name alone
	// as the key.
	oldDB := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "core"), 0o700); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(filepath.Join(dir, "core", "core.db"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"alice", "bob"} {
			if err := st.PutIdentity(&store.Identity{ID: "id-" + name, Name: name, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		st.Close()
		return dir
	}
	dir := oldDB(t)

	// Nothing says which domain the service had: nothing is assigned, and
	// in particular not the one domain there happens to be.
	s := domainsCore(t, dir, "", "https://old.example")
	if got, err := s.Store().GetIdentity("id-alice"); err != nil || got.Domain != "" {
		t.Fatalf("without a legacy domain: %+v %v", got, err)
	}
	s.Close()

	// As an upgrade finds it: the stored choice, and that domain served.
	s = domainsCore(t, dir, "https://Old.Example/", "https://old.example")
	alice, err := s.Store().GetIdentityByAddress("alice", "old.example")
	if err != nil || alice.ID != "id-alice" || alice.Domain != "old.example" {
		t.Fatalf("after the first start that knows the domain: %+v %v", alice, err)
	}
	if _, err := s.Store().GetIdentityByAddress("alice", ""); !errors.Is(err, store.ErrNotFound) {
		t.Error("the name alone still finds alice")
	}
	if why := refused(t, s, "old.example", "alice"); !strings.Contains(why, "already in use") {
		t.Errorf("a second alice@old.example: %q", why)
	}
	s.Close()

	// Another domain is added. The stored choice is still there, as it
	// always will be, and changes nothing a second time.
	s = domainsCore(t, dir, "https://old.example", "https://new.example", "https://old.example")
	if got, _ := s.Store().GetIdentity("id-alice"); got.Address() != "alice@old.example" {
		t.Fatalf("alice moved: %s", got.Address())
	}
	if got := s.NWCRelayFor(alice); got != "wss://old.example/relay" {
		t.Errorf("alice's connection strings now name %q", got)
	}
	newOn(t, s, "new.example", "alice") // the name is free on the new one
	s.Close()

	// The old domain leaves the service altogether. alice stays on it (the
	// operator decides what becomes of her), may still be edited, and the
	// relay of a domain that is no longer ours is never dialled as ours.
	s = domainsCore(t, dir, "https://old.example", "https://new.example")
	defer s.Close()
	alice, _ = s.Store().GetIdentity("id-alice")
	if alice.Address() != "alice@old.example" || s.ServesDomain(alice.Domain) {
		t.Fatalf("alice = %s, served %v", alice.Address(), s.ServesDomain(alice.Domain))
	}
	alice.DisplayName = "Alice"
	if err := s.UpdateIdentity(alice); err != nil {
		t.Errorf("editing an identity on a domain that left: %v", err)
	}
	for _, r := range s.RelaysFor(alice) {
		if strings.Contains(r, "old.example") {
			t.Errorf("a receipt for alice would be sent to %s", r)
		}
	}

	// An upgrade that finds the old domain already gone from the interface
	// still puts the identities where they were, not on whatever is served
	// now: they are stranded there, which the Admin UI reports, and that is
	// the truth about them.
	gone := domainsCore(t, oldDB(t), "https://old.example", "https://new.example")
	defer gone.Close()
	if got, _ := gone.Store().GetIdentity("id-bob"); got.Address() != "bob@old.example" {
		t.Errorf("bob, whose domain was gone at the upgrade: %s", got.Address())
	}
}

func TestLegacyInvoicesVerifyAfterAnIdentityMoves(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "core"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "core", "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIdentity(&store.Identity{ID: "legacy", Name: "alice"}); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	if err := st.PutInvoice(&store.Invoice{PaymentHash: hash, IdentityID: "legacy", State: store.InvoiceSettled, Bolt11: "lnbc1test"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	s := domainsCore(t, dir, "https://old.example", "https://old.example", "https://new.example")
	ctx := context.Background()
	if _, err := s.Verify(ctx, hash, "alice", "old.example"); err != nil {
		s.Close()
		t.Fatalf("legacy invoice after upgrade: %v", err)
	}
	id, err := s.Store().GetIdentity("legacy")
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	id.Domain = "new.example"
	if err := s.UpdateIdentity(id); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if v, err := s.Verify(ctx, hash, "alice", "old.example"); err != nil || !v.Settled {
		s.Close()
		t.Fatalf("legacy invoice at its original address after a move: %+v %v", v, err)
	}
	if _, err := s.Verify(ctx, hash, "alice", "new.example"); err == nil {
		s.Close()
		t.Fatal("a legacy invoice verifies at the destination address")
	}
	s.Close()

	s = domainsCore(t, dir, "https://old.example", "https://old.example", "https://new.example")
	defer s.Close()
	if _, err := s.Verify(ctx, hash, "alice", "old.example"); err != nil {
		t.Fatalf("legacy invoice after a move and restart: %v", err)
	}
	if _, err := s.Verify(ctx, hash, "alice", "new.example"); err == nil {
		t.Fatal("a restart reassigned the legacy invoice to the destination address")
	}
}

// A name that is already taken on the domain the service had does not stop the
// service from starting: that identity is left without a domain.
func TestAssigningDomainsSurvivesAClash(t *testing.T) {
	dir := t.TempDir()
	s := domainsCore(t, dir, "", "https://a.example")
	taken := newOn(t, s, "a.example", "alice")
	s.Close()
	st, err := store.Open(filepath.Join(dir, "core", "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alice", "bob"} { // two from before domains
		if err := st.PutIdentity(&store.Identity{ID: "old-" + name, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	s = domainsCore(t, dir, "https://a.example", "https://a.example")
	defer s.Close()
	if got, err := s.Store().GetIdentityByAddress("alice", "a.example"); err != nil || got.ID != taken.ID {
		t.Errorf("alice@a.example changed hands: %+v %v", got, err)
	}
	if got, _ := s.Store().GetIdentity("old-alice"); got == nil || got.Domain != "" {
		t.Errorf("the clashing identity: %+v", got)
	}
	if got, _ := s.Store().GetIdentity("old-bob"); got == nil || got.Domain != "a.example" {
		t.Errorf("the one that did not clash: %+v", got)
	}
	// It can still be found, and moved off by its name being changed or
	// its being deleted.
	if got, err := s.Store().GetIdentityByAddress("alice", ""); err != nil || got.ID != "old-alice" {
		t.Errorf("the identity without a domain is unreachable: %+v %v", got, err)
	}
	if err := s.DeleteIdentity("old-alice"); err != nil {
		t.Errorf("deleting it: %v", err)
	}
}
