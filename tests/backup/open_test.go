package backup_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/git2-project/git2-deploy/internal/backup"
)

// Plain http is allowed only on this machine, so it is always path style:
// virtual-host style would send http://<bucket>.localhost to DNS or a
// proxy instead.
func TestPlainHTTPStaysOnThisMachine(t *testing.T) {
	for _, scheme := range []string{"http", "HTTP", "Http"} {
		t.Run(scheme, func(t *testing.T) { pathStyleOn(t, scheme) })
	}
}

func pathStyleOn(t *testing.T, scheme string) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("ETag", `"x"`)
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	tg := backup.Target{Kind: backup.KindS3, Bucket: "acme-git2", Prefix: "git2/", Region: "us-east-1", Endpoint: scheme + "://localhost" + port}
	b, err := backup.Open(context.Background(), tg, s3Creds)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.WriteAll(context.Background(), "backups/latest", []byte("x\n"), nil); err != nil {
		t.Fatalf("write through a path-style endpoint: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 || seen[0] != "localhost"+port+" /acme-git2/git2/backups/latest" {
		t.Errorf("requests = %q, want path style on localhost%s, under the target's prefix", seen, port)
	}
}

// Open checks the target itself: backup-svc may call it without going
// through git2ctl's LoadConfig.
func TestOpenRefusesPlainHTTPToAnotherHost(t *testing.T) {
	tg := backup.Target{Kind: backup.KindS3, Bucket: "acme-git2", Region: "us-east-1", Endpoint: "http://minio.example.test"}
	if b, err := backup.Open(context.Background(), tg, s3Creds); err == nil {
		b.Close()
		t.Fatal("Open built a client for plain http to another host")
	}
}
