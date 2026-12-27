package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.frostmoln.internal/oidc"
	"gopkg.in/yaml.v3"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/clicreds"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
)

// signInTimeout bounds one sign-in; the approval is immediate, so nothing waits for a person.
const signInTimeout = 2 * time.Minute

// signIn signs a customer in with the device login of `fm auth login`, approves it with the
// calls the portal's /device page makes, and writes the fm config the provider reads the
// session from. The returned function ends the session.
//
// A refused password is never tried again: ten wrong ones lock the account.
func signIn(ctx context.Context, api, email, password, path string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	var c oidc.Client
	cfg, err := c.FetchCLIConfig(ctx, api) // refuses an endpoint that is not https
	if err != nil {
		return nil, err
	}
	idp, err := c.Discover(ctx, cfg.Issuer)
	if err != nil {
		return nil, err
	}
	device, err := c.StartDeviceAuth(ctx, idp, cfg.ClientID)
	if err != nil {
		return nil, err
	}
	// The lookup opens the approval window. It answers 410 until the identity provider has
	// indexed the new code. It carries no password, so asking again is safe.
	for attempt := 1; ; attempt++ {
		status, err := postJSON(ctx, api+"/v1/auth/device/lookup", map[string]string{"userCode": device.UserCode})
		if err == nil {
			break
		}
		if status != http.StatusGone || attempt == 5 {
			return nil, err
		}
		time.Sleep(time.Second)
	}
	if _, err := postJSON(ctx, api+"/v1/auth/device/approve",
		map[string]string{"userCode": device.UserCode, "loginName": email, "password": password}); err != nil {
		return nil, err
	}
	token, err := c.PollToken(ctx, idp, cfg.ClientID, device.DeviceCode, device.Interval)
	if err != nil {
		return nil, err
	}
	signOut := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		refresh := token.RefreshToken
		if r, err := clicreds.Resolve(clicreds.Options{Path: path}); err == nil && r.RefreshToken != "" {
			refresh = r.RefreshToken // the provider replaces it when it renews the session
		}
		if err := c.Revoke(ctx, idp.RevocationEndpoint, cfg.ClientID, refresh); err != nil {
			fmt.Printf("signing out: %.500q\n", err)
		}
	}
	config, err := yaml.Marshal(map[string]any{
		"api_endpoint": api,
		"credentials": map[string]any{
			"access_token": token.AccessToken, "refresh_token": token.RefreshToken, "expires_at": token.ExpiresAt(),
		},
	})
	if err == nil {
		err = os.WriteFile(path, config, 0o600)
	}
	if err != nil {
		signOut()
		return nil, err
	}
	return signOut, nil
}

// postJSON returns the answer's status, and an error unless it is 2xx. The error carries the
// server's code, never the request.
func postJSON(ctx context.Context, url string, body any) (int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{CheckRedirect: oidc.RefuseUnsafeRedirect}).Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 == 2 {
		return resp.StatusCode, nil
	}
	var answer struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&answer)
	return resp.StatusCode, fmt.Errorf("%s: %s %s", url, resp.Status, answer.Error.Code)
}

// startSession signs the test customer in, removes what an earlier run left in its tenant, and
// returns the environment sessionTests run in and the function that ends the session.
func startSession(ctx context.Context, email, password string, interval time.Duration) (env []string, end func(), err error) {
	if email == "" || password == "" {
		return nil, nil, errors.New("FROSTMOLN_TEST_USER_EMAIL and FROSTMOLN_TEST_USER_PASSWORD are not both set")
	}
	dir, err := os.MkdirTemp("", "live-acceptance-session-")
	if err != nil {
		return nil, nil, err
	}
	removeDir := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "config.yaml")
	signOut, err := signIn(ctx, strings.TrimRight(os.Getenv("FROSTMOLN_API_ENDPOINT"), "/"), email, password, path)
	if err != nil {
		removeDir()
		return nil, nil, err
	}
	end = func() { signOut(); removeDir() }

	c, err := client.NewSessionClient(clicreds.Options{Path: path})
	if err == nil {
		err = c.Configure(ctx)
	}
	if err != nil {
		end()
		return nil, nil, err
	}
	if left := sweep(ctx, c, sessionCollections, interval, sweepTimeout); len(left) > 0 {
		end()
		return nil, nil, fmt.Errorf("leftovers of an earlier run not removed: %s", strings.Join(left, ", "))
	}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "FROSTMOLN_API_KEY=") { // it would win over the session
			env = append(env, kv)
		}
	}
	return append(env, "FROSTMOLN_CLI_CONFIG="+path), end, nil
}
