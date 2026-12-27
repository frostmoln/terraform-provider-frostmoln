package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakePortal is identity and the identity provider: it issues a session only for a code that
// was looked up and then approved with the right password.
type fakePortal struct {
	url                string
	early              int // how many lookups come before the code is indexed
	lookedUp, approved bool
	approvals          int
	keys               map[string]string
	revoked            string
}

func (f *fakePortal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	refuse := func(status int, code string) {
		answer(status, map[string]any{"error": map[string]string{"code": code}})
	}
	var body map[string]string
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/") {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	signedIn := r.Header.Get("Authorization") == "Bearer access"
	switch path := r.URL.Path; {
	case path == "/v1/auth/cli-config":
		answer(200, map[string]string{"issuer": f.url, "clientId": "fm"})
	case path == "/.well-known/openid-configuration":
		answer(200, map[string]string{
			"issuer": f.url, "token_endpoint": f.url + "/token",
			"device_authorization_endpoint": f.url + "/device", "revocation_endpoint": f.url + "/revoke",
		})
	case path == "/device":
		answer(200, map[string]any{"device_code": "d", "user_code": "BCDF-GHJK", "interval": 1})
	case path == "/v1/auth/device/lookup" && f.early > 0:
		f.early--
		refuse(410, "DEVICE_CODE_INVALID")
	case path == "/v1/auth/device/lookup":
		f.lookedUp = body["userCode"] == "BCDF-GHJK"
		answer(200, map[string]any{})
	case path == "/v1/auth/device/approve":
		f.approvals++
		if !f.lookedUp || body["loginName"] != "a@example.test" || body["password"] != "right" { // pragma: allowlist secret
			refuse(401, "INVALID_CREDENTIALS")
			return
		}
		f.approved = true
		w.WriteHeader(http.StatusNoContent)
	case path == "/token" && f.approved:
		answer(200, map[string]any{"access_token": "access", "refresh_token": "refresh", "expires_in": 3600})
	case path == "/token":
		answer(400, map[string]string{"error": "authorization_pending"})
	case path == "/revoke":
		f.revoked = r.FormValue("token")
	case !signedIn:
		refuse(401, "UNAUTHORIZED")
	case path == "/v1/me":
		answer(200, map[string]string{"id": "u1", "tenantId": "t1"})
	case path == "/v1/tenants/t1/api-keys":
		list := []map[string]string{}
		for id, name := range f.keys {
			list = append(list, map[string]string{"id": id, "name": name})
		}
		answer(200, map[string]any{"apiKeys": list})
	case r.Method == http.MethodDelete:
		delete(f.keys, strings.TrimPrefix(path, "/v1/tenants/t1/api-keys/"))
		w.WriteHeader(http.StatusNoContent)
	default:
		refuse(404, "NOT_FOUND")
	}
}

func newPortal(t *testing.T) *fakePortal {
	t.Helper()
	f := &fakePortal{keys: map[string]string{"k1": "acctest-apikey-1", "k2": "acctest-ab12cd34-create"}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	t.Setenv("FROSTMOLN_API_ENDPOINT", srv.URL+"/")
	t.Setenv("FROSTMOLN_API_KEY", "k")
	t.Setenv("TMPDIR", t.TempDir())
	return f
}

func TestStartSession(t *testing.T) {
	f := newPortal(t)
	f.early = 1
	env, end, err := startSession(context.Background(), "a@example.test", "right", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.keys) != 1 || f.keys["k2"] == "" {
		t.Errorf("after the sweep: %v", f.keys)
	}
	if slices.Contains(env, "FROSTMOLN_API_KEY=k") {
		t.Error("the tests would use the API key instead of the session")
	}
	path, ok := strings.CutPrefix(env[len(env)-1], "FROSTMOLN_CLI_CONFIG=")
	if fi, err := os.Stat(path); !ok || err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("session file %q: %v, %v", path, fi, err)
	}
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	renewed := strings.Replace(string(config), "refresh_token: refresh", "refresh_token: renewed", 1)
	if err := os.WriteFile(path, []byte(renewed), 0o600); err != nil {
		t.Fatal(err)
	}
	end()
	if _, err := os.Stat(path); f.revoked != "renewed" || !os.IsNotExist(err) {
		t.Errorf("after the end: revoked %q, session file: %v", f.revoked, err)
	}
}

func TestStartSessionRefusedPasswordIsNotRetried(t *testing.T) {
	f := newPortal(t)
	_, _, err := startSession(context.Background(), "a@example.test", "wr0ng", time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "INVALID_CREDENTIALS") || strings.Contains(err.Error(), "wr0ng") {
		t.Errorf("error %v", err)
	}
	if f.approvals != 1 {
		t.Errorf("%d approvals, want 1", f.approvals)
	}
}
