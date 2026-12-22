package homenet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApproverSendsTheApprovalTokenNotTheMCPOneAndOnlyForRealIDs(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "mcp.token"), []byte("mcp-secret\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "approve.token"), []byte("approve-secret\n"), 0o600)
	var gotPath, gotAuth, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotMethod = r.URL.Path, r.Header.Get("Authorization"), r.Method
		w.Write([]byte(`{"status":"done"}`))
	}))
	defer srv.Close()
	a := NewApprover(Config{TokenFile: filepath.Join(dir, "mcp.token")})
	a.base = srv.URL
	out, err := a.Decide(context.Background(), "0123456789ab", true)
	if err != nil || !strings.Contains(out, "done") {
		t.Fatal(out, err)
	}
	if gotMethod != "POST" || gotPath != "/api/v1/proposals/0123456789ab/approve" || gotAuth != "Bearer approve-secret" {
		t.Fatal(gotMethod, gotPath, gotAuth)
	}
	if _, err := a.Decide(context.Background(), "0123456789ab", false); err != nil || !strings.HasSuffix(gotPath, "/reject") {
		t.Fatal("reject goes to /reject:", gotPath, err)
	}
	for _, bad := range []string{"../../mcp", "0123456789abc", "", "ZZZZZZZZZZZZ", "0123456789a/"} {
		if _, err := a.Decide(context.Background(), bad, true); err == nil {
			t.Fatal("a malformed id is refused before any request:", bad)
		}
	}
	os.Remove(filepath.Join(dir, "approve.token"))
	if _, err := a.Decide(context.Background(), "0123456789ab", true); err == nil {
		t.Fatal("no token, no call")
	}
}
