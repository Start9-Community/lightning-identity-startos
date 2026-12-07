package httpx

import (
	"net/http"
	"testing"
)

// Only a connection made over loopback with no X-Forwarded-For is from this
// host. Everything the OS proxy passes on carries that header, and a host
// that reaches the container directly does not come from loopback.
func TestFromThisHost(t *testing.T) {
	for _, c := range []struct {
		remote, forwarded string
		want              bool
	}{
		{"127.0.0.1:40000", "", true},
		{"[::1]:40000", "", true},
		{"[::ffff:127.0.0.1]:40000", "", true},
		{"127.0.0.1:40000", "203.0.113.7", false},
		{"10.0.3.1:40000", "", false},
		{"192.0.2.10:40000", "", false},
		{"[2001:db8::1]:40000", "", false},
		{"127.0.0.1", "", false},
		{"", "", false},
	} {
		r := &http.Request{RemoteAddr: c.remote, Header: http.Header{}}
		if c.forwarded != "" {
			r.Header.Set("X-Forwarded-For", c.forwarded)
		}
		if got := FromThisHost(r); got != c.want {
			t.Errorf("from %q, forwarded for %q: %v, want %v", c.remote, c.forwarded, got, c.want)
		}
	}
	if FromThisHost(nil) {
		t.Error("no request at all counts as this host")
	}
}
