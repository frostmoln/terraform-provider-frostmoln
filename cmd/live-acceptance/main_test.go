package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
)

// A test renamed in its package must be renamed in liveTests too, on the PR and
// not on the next nightly run.
func TestLiveTestsExist(t *testing.T) {
	if total != 22 {
		t.Errorf("%d live tests, want 22", total)
	}
	type test struct{ pkg, name string }
	var tests []test
	for pkg, name := range liveTests {
		tests = append(tests, test{pkg, name})
	}
	for _, name := range sessionTests {
		tests = append(tests, test{sessionPkg, name})
	}
	for _, tc := range tests {
		pkg, name := tc.pkg, tc.name
		files, err := filepath.Glob(filepath.Join("..", "..", "internal", pkg, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range files {
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			found = found || regexp.MustCompile(`(?m)^func `+name+`\(`).Match(src)
		}
		if !found {
			t.Errorf("internal/%s has no %s", pkg, name)
		}
	}
}

func TestKeyExpiryProblem(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"2027-01-25T17:50:20Z": "",
		"2027-01-19T00:00:00Z": "renew the API key, it expires 2027-01-19",
		"2027-01-01T00:00:00Z": "renew the API key, it expires 2027-01-01",
		"":                     "the API key's expiry is not known",
	} {
		if got := keyExpiryProblem(in, now); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// fakeTenant holds, by the literal path that deletes it, each resource as its
// backend lists it. A VPC is refused without force.
type fakeTenant struct {
	mu      sync.Mutex
	items   map[string]string
	missing string // a list that answers without its field
	outage  int    // how many lists fail first
	stuck   string // a path whose delete is accepted and does nothing
	onList  func(path string)
}

func (f *fakeTenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1/tenants/t1")
	if r.Method == http.MethodGet {
		if f.onList != nil {
			f.onList(path)
		}
		if f.outage > 0 {
			f.outage--
			http.Error(w, `{}`, http.StatusBadGateway)
			return
		}
		field := map[string]string{
			"/volumes": "volumes", "/security-groups": "securityGroups", "/subnets": "subnets", "/vpcs": "vpcs",
			"/sshkeys": "keys", "/buckets": "buckets", "/credentials": "credentials",
			"/public-ips": "publicIps",
		}[path]
		if field == "" || path == f.missing {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		list := []string{}
		for p, body := range f.items {
			if strings.HasPrefix(p, path+"/") {
				list = append(list, body)
			}
		}
		_, _ = w.Write([]byte(`{"` + field + `":[` + strings.Join(list, ",") + `]}`))
		return
	}
	if _, ok := f.items[path]; !ok {
		http.Error(w, `{}`, http.StatusNotFound)
		return
	}
	if strings.HasPrefix(path, "/vpcs/") && r.URL.Query().Get("force") != "true" {
		http.Error(w, `{}`, http.StatusConflict)
		return
	}
	if path != f.stuck {
		delete(f.items, path)
	}
	w.WriteHeader(http.StatusNoContent)
}

func newTenant(t *testing.T, items map[string]string) (*fakeTenant, *client.Client) {
	t.Helper()
	f := &fakeTenant{items: items}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := client.NewClient(srv.URL, "k")
	c.SetTenantIDForTest("t1")
	return f, c
}

func TestSweep(t *testing.T) {
	f, c := newTenant(t, map[string]string{
		"/volumes/v1":           `{"id":"v1","name":"acctest-vol-1"}`,
		"/volumes/v2":           `{"id":"v2","name":"kept"}`,
		"/security-groups/g1":   `{"id":"g1","name":"acctest-sg-1"}`,
		"/subnets/n1":           `{"id":"n1","name":"acctest-subnet-1"}`,
		"/vpcs/p1":              `{"id":"p1","name":"acctest-vpc-1"}`,
		"/sshkeys/acctest-key":  `{"name":"acctest-key","fingerprint":"f"}`, // no id
		"/buckets/acctest-b":    `{"name":"acctest-b"}`,
		"/credentials/AKIA1":    `{"accessKeyId":"AKIA1","name":"acctest-cred-1"}`, // no id
		"/credentials/AKIAKEEP": `{"accessKeyId":"AKIAKEEP","name":"kept"}`,
		"/public-ips/i1":        `{"id":"i1","tags":{"acctest":"acctest-public-ip-1"}}`,
		"/public-ips/i2":        `{"id":"i2","tags":{"acctest":"kept"}}`,
		"/public-ips/i3":        `{"id":"i3"}`,
		"/public-ips/i4":        `{"id":"i4","tags":{"other":"acctest-x"}}`,
	})
	f.outage = 2
	if left := sweep(context.Background(), c, collections, time.Millisecond, 10*time.Second); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	if len(f.items) != 5 || f.items["/volumes/v2"] == "" || f.items["/credentials/AKIAKEEP"] == "" ||
		f.items["/public-ips/i2"] == "" || f.items["/public-ips/i3"] == "" || f.items["/public-ips/i4"] == "" {
		t.Errorf("after the sweep: %v", f.items)
	}
}

func TestSweepReportsWhatStays(t *testing.T) {
	f, c := newTenant(t, map[string]string{"/vpcs/p1": `{"id":"p1","name":"acctest-vpc-1"}`})
	f.stuck = "/vpcs/p1"
	f.missing = "/subnets"
	// Stopped in the middle of the second pass: what that one did not reach is not reported.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passes := 0
	f.onList = func(path string) {
		if path == "/subnets" {
			if passes++; passes == 2 {
				cancel()
			}
		}
	}
	left := sweep(ctx, c, collections, time.Millisecond, time.Minute)
	if !slices.Equal(left, []string{"subnets", "vpcs"}) {
		t.Errorf("left %v", left)
	}
}

func TestSweepRefusesAnUnusableID(t *testing.T) {
	for _, id := range []string{"", ".", "..", "a/b", "a?b"} {
		f, c := newTenant(t, map[string]string{"/vpcs/x": `{"id":"` + id + `","name":"acctest-vpc-1"}`, "/vpcs": "the collection"})
		if left := sweep(context.Background(), c, collections, time.Millisecond, 50*time.Millisecond); len(left) == 0 || len(f.items) != 2 {
			t.Errorf("id %q: left %v, items %v", id, left, f.items)
		}
	}
}

// Every test binary is a script here: one fails, one skips, one is missing, one
// exits red after a pass, and the rest pass.
func TestRunTestsCountsOnlyPasses(t *testing.T) {
	dir := t.TempDir()
	body := map[string]string{
		"resource/vpc":    "echo '--- FAIL: TestAccVPC_basic (1.00s)'; exit 1",
		"resource/volume": "echo '--- SKIP: TestAccVolume_basic (0.00s)'",
		"resource/subnet": "echo '--- PASS: TestAccSubnet_basic (1.00s)'; exit 2",
	}
	for pkg, name := range liveTests {
		if pkg == "resource/bucket" {
			continue
		}
		script := body[pkg]
		if script == "" {
			// Fails unless its working directory is its own.
			script = "mkdir mine && echo '--- PASS: " + name + " (1.00s)'"
		}
		if err := os.WriteFile(filepath.Join(dir, binary(pkg)), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // executable on purpose
			t.Fatal(err)
		}
	}
	want := []string{"TestAccBucket_basic", "TestAccSubnet_basic", "TestAccVPC_basic", "TestAccVolume_basic"}
	if got := runTests(context.Background(), dir); !slices.Equal(got, want) {
		t.Errorf("not passed: %v, want %v", got, want)
	}
}
