package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{
		"pay.example":              "pay.example",
		"PAY.Example":              "pay.example",
		"pay.example:443":          "pay.example",
		"pay.example.":             "pay.example",
		"Pay.Example.:8443":        "pay.example",
		" pay.example ":            "pay.example",
		"a.example, b.example":     "a.example", // a forwarded list: the first is the original
		"127.0.0.1:8080":           "127.0.0.1",
		"localhost":                "localhost",
		"":                         "",
		"..":                       "",
		"../etc":                   "",
		"a/b":                      "",
		".pay.example":             "",
		"pay..example":             "",
		"-pay.example":             "",
		"pay.example/":             "",
		"pay example":              "",
		"[::1]:8080":               "",
		"xn--bcher-kva.example":    "xn--bcher-kva.example",
		strings.Repeat("a", 64):    "", // a label is at most 63
		strings.Repeat("ab.", 100): "", // 300 characters
	} {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// Which domain a request is for. With one domain served, any name will do,
// as it always has; with several, only a served name does.
func TestDomainFor(t *testing.T) {
	one := &Doc{Domains: []string{"a.example"}}
	for _, host := range []string{"a.example", "A.EXAMPLE:443", "box.local", "abcdef.onion", "10.0.0.5:8080", ""} {
		if got := one.DomainFor(host); got != "a.example" {
			t.Errorf("one domain, host %q: %q", host, got)
		}
	}
	two := &Doc{Domains: []string{"a.example", "b.example"}}
	for host, want := range map[string]string{
		"a.example":      "a.example",
		"B.Example:443":  "b.example",
		"b.example.":     "b.example",
		"c.example":      "",
		"box.local":      "",
		"":               "",
		"a.example.evil": "",
		"xa.example":     "",
	} {
		if got := two.DomainFor(host); got != want {
			t.Errorf("two domains, host %q: %q, want %q", host, got, want)
		}
	}
	// A domain and a subdomain of it are two domains like any other two:
	// names are matched whole, never by their ending.
	nested := &Doc{Domains: []string{"example.com", "pay.example.com"}}
	for host, want := range map[string]string{
		"example.com":         "example.com",
		"pay.example.com":     "pay.example.com",
		"PAY.example.com:443": "pay.example.com",
		"www.example.com":     "",
		"x.pay.example.com":   "",
		"com":                 "",
	} {
		if got := nested.DomainFor(host); got != want {
			t.Errorf("a domain and its subdomain, host %q: %q, want %q", host, got, want)
		}
	}
	if got := (&Doc{}).DomainFor("a.example"); got != "" {
		t.Errorf("no domain served, yet %q", got)
	}
}

// The same name on two domains is two identities, and a lookup without a
// domain finds neither.
func TestFindNeedsTheDomain(t *testing.T) {
	d := &Doc{Domains: []string{"a.example", "b.example"}, Identities: []Entry{
		{Name: "alice", Domain: "a.example", ZapPubkey: "A"},
		{Name: "alice", Domain: "b.example", ZapPubkey: "B"},
		{Name: "bob", Domain: "b.example", ZapPubkey: "C"},
	}}
	if e := d.Find("a.example", "ALICE"); e == nil || e.ZapPubkey != "A" {
		t.Errorf("alice@a.example = %+v", e)
	}
	if e := d.Find("b.example", "alice"); e == nil || e.ZapPubkey != "B" {
		t.Errorf("alice@b.example = %+v", e)
	}
	if e := d.Find("a.example", "bob"); e != nil {
		t.Errorf("bob was found on a domain he is not on: %+v", e)
	}
	if e := d.Find("", "alice"); e != nil {
		t.Errorf("a lookup without a domain found %+v", e)
	}
}

// A document written before identities had domains is read as what it
// meant: one domain, with every identity on it, served where it was.
func TestOldDocumentIsReadAsOneDomain(t *testing.T) {
	dir := t.TempDir()
	old := `{"domain":"Pay.Example","base_url":"https://pay.example/","relay_url":"wss://pay.example/relay",
	  "identities":[{"name":"Alice","zap_pubkey":"A"}]}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	d := NewWatcher(dir).Doc()
	if len(d.Domains) != 1 || d.Domains[0] != "pay.example" {
		t.Fatalf("domains = %v", d.Domains)
	}
	e := d.Find(d.DomainFor("anything.local"), "alice")
	if e == nil {
		t.Fatal("alice is gone")
	}
	if e.Domain != "pay.example" || e.Address() != "alice@pay.example" || e.BaseURL != "https://pay.example" {
		t.Errorf("alice = %+v", e)
	}

	// A new document says where each domain is served, and that is kept.
	now := &Doc{Domains: []string{"a.example", "B.example"}, Identities: []Entry{
		{Name: "alice", Domain: "B.example", BaseURL: "https://b.example:8443/"},
		{Name: "carol", Domain: "c.example"}, // on a domain no longer served, and not told where
	}}
	if err := Write(dir, now); err != nil {
		t.Fatal(err)
	}
	d = NewWatcher(dir).Doc()
	if e := d.Find("b.example", "alice"); e == nil || e.BaseURL != "https://b.example:8443" {
		t.Errorf("alice@b.example = %+v", e)
	}
	if e := d.Find("c.example", "carol"); e == nil || e.BaseURL != "https://c.example" {
		t.Errorf("carol@c.example = %+v", e)
	}
	if d.DomainFor("c.example") != "" {
		t.Error("c.example is served although the document does not list it")
	}
}
