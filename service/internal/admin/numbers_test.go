package admin

import (
	"net/url"
	"strings"
	"testing"
)

// A number field the server cannot read is refused, never taken as 0. For a
// connection that matters most: 0 means "no limit", and a browser's number
// input accepts "1e5" and sends it as typed.
func TestConnectionLimitsThatCannotBeReadAreRefused(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	loc, refused := a.create("alice", "pay.example")
	if loc == "" {
		t.Fatal(refused)
	}
	id := strings.TrimPrefix(loc, "/identities/")
	conns := func() int {
		cs, err := a.svc.Store().ListConnections(id)
		if err != nil {
			t.Fatal(err)
		}
		return len(cs)
	}
	base := func() url.Values {
		return url.Values{"label": {"phone"}, "m_get_info": {"on"}, "m_pay_invoice": {"on"}, "budget_period": {"weekly"}}
	}
	for _, c := range []struct{ field, value, want string }{
		{"budget_sat", "1e5", "the budget must be a whole number of sats"},
		{"budget_sat", "50,000", "the budget must be a whole number of sats"},
		{"budget_sat", "-1", "the budget must be a whole number of sats"},
		{"budget_sat", "9223372036854775807", "the budget must be a whole number of sats"}, // times 1000 would wrap
		{"max_pay_sat", "1.5", "the per-payment limit must be a whole number of sats"},
		{"max_pay_sat", "ten", "the per-payment limit must be a whole number of sats"},
		{"expires_days", "1e1", "the number of days until it expires must be a whole number from 0 to 36,500"},
		{"expires_days", "-3", "the number of days until it expires"},
	} {
		form := base()
		form.Set(c.field, c.value)
		a.post(loc+"/connections", form)
		if page := a.page(loc); !strings.Contains(page, "Connection not created") || !strings.Contains(page, c.want) {
			t.Errorf("%s=%q: not refused with %q", c.field, c.value, c.want)
		}
		if n := conns(); n != 0 {
			t.Fatalf("%s=%q: a connection was created (%d)", c.field, c.value, n)
		}
	}

	// Left empty, or 0, a limit is "none"; a plain number is that number.
	form := base()
	form.Set("budget_sat", "10000")
	form.Set("max_pay_sat", "")
	form.Set("expires_days", "30")
	a.post(loc+"/connections", form)
	cs, _ := a.svc.Store().ListConnections(id)
	if len(cs) != 1 || cs[0].BudgetMsat != 10_000_000 || cs[0].MaxPayMsat != 0 || cs[0].ExpiresAt == nil {
		t.Fatalf("connection: %+v", cs)
	}
}

// The same for a balance adjustment, where sats times 1000 must not wrap
// into a different amount, and for the identity's comment length.
func TestOtherNumberFieldsAreRefusedWhenTheyCannotBeRead(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	loc, refused := a.create("alice", "pay.example")
	if loc == "" {
		t.Fatal(refused)
	}
	id := strings.TrimPrefix(loc, "/identities/")
	for _, amount := range []string{"1e5", "0", "-5", "", "9223372036854775807", "2100000000000001"} {
		a.post(loc+"/adjust", url.Values{"amount_sat": {amount}, "direction": {"credit"}})
		if page := a.page(loc); !strings.Contains(page, "Not adjusted") {
			t.Errorf("an adjustment of %q sats was not refused", amount)
		}
	}
	if bal, _ := a.svc.Balance(id); bal.Adjusted != 0 {
		t.Fatalf("a refused adjustment changed the balance: %d msat", bal.Adjusted)
	}
	a.post(loc+"/adjust", url.Values{"amount_sat": {"2500"}, "direction": {"credit"}})
	if bal, _ := a.svc.Balance(id); bal.Adjusted != 2_500_000 {
		t.Fatalf("a credit of 2,500 sats: %d msat", bal.Adjusted)
	}

	a.post(loc+"/update", url.Values{"name": {"alice"}, "domain": {"pay.example"}, "display_name": {"changed"}, "min_sat": {"1"}, "max_sat": {"100000"}, "comment_allowed": {"2e2"}})
	if page := a.page(loc); !strings.Contains(page, "Not saved") || !strings.Contains(page, "the comment length allowed must be a whole number from 0 to 1,024") {
		t.Error("a comment length that cannot be read was not refused")
	}
	if got, _ := a.svc.Store().GetIdentity(id); got.DisplayName == "changed" {
		t.Fatal("the form was saved with a comment length that cannot be read")
	}
}

// Lowering a cap: a number that cannot be read must not reach the guard as
// zero, which would lower the cap to nothing.
func TestLowerCapsRefusesWhatItCannotRead(t *testing.T) {
	a := newAdminOn(t, t.TempDir(), "pay.example")
	defer a.svc.Close()
	for _, form := range []url.Values{
		{"max_pay_sat": {"1e4"}, "max_24h_sat": {"50000"}},
		{"max_pay_sat": {"1000"}, "max_24h_sat": {"5e4"}},
		{"max_pay_sat": {"-1"}, "max_24h_sat": {"50000"}},
	} {
		a.post("/sending/lower-caps", form)
		// No guard is running here, so a request that got as far as the
		// guard would fail in a different way: with its socket's error.
		if page := a.page("/"); !strings.Contains(page, "Caps not changed") || !strings.Contains(page, "must be a whole number of sats") {
			t.Errorf("%v: not refused before the guard was asked", form)
		}
	}
}
