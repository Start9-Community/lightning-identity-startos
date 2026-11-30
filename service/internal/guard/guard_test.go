package guard

import (
	"context"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The spend credential is tried on a streaming call. An LND that accepts the
// connection, answers 200 and then sends nothing must not hold the guard's
// loop: the probe gives up after its deadline and reports "not refused".
func TestSpendProbeTimeout(t *testing.T) {
	defer func(d time.Duration) { credentialProbeTimeout = d }(credentialProbeTimeout)
	credentialProbeTimeout = 300 * time.Millisecond
	requested := make(chan struct{}, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case requested <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := New(Config{
		LNDRestURL: srv.URL, LNDCAFile: caFile,
		CredentialsDir: filepath.Join(dir, "credentials"), StateDir: filepath.Join(dir, "guard"),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.spendPath(), []byte("probe credential"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan bool, 1)
	go func() { returned <- g.spendRefused(ctx) }()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("the spend probe did not reach the stalled endpoint")
	}
	select {
	case refused := <-returned:
		if refused {
			t.Fatal("a stalled stream was mistaken for a credential refusal")
		}
	case <-time.After(credentialProbeTimeout + 5*time.Second):
		t.Fatal("a stalled spend probe blocks renewal and authorization polling")
	}
}
