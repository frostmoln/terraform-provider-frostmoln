// Command live-acceptance runs the provider's live acceptance tests against a
// real Frostmoln environment and exits non-zero unless every one of them passed.
//
// Dockerfile.acceptance ships it with one compiled test binary per package and a
// pinned Terraform. In order, it:
//
//  1. removes the acctest-* resources an interrupted run left in the API key's tenant;
//  2. runs the tests in liveTests;
//  3. writes one line of result to TERMINATION_LOG, where Kubernetes reads it.
//
// It also fails when the API key is close to its expiry. Do not run it while another run uses the same tenant: step 1
// deletes that run's resources.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
)

// liveTests are the live tests that must pass, by package under internal/. They
// are named rather than counted: a package whose tests all skip still reports
// ok, and a renamed test would drop out of a -run pattern unnoticed.
var liveTests = map[string]string{
	"datasource/flavor":                       "TestAccDataSourceFlavor_byName",
	"datasource/flavors":                      "TestAccDataSourceFlavors_list",
	"datasource/image":                        "TestAccDataSourceImage_byName",
	"datasource/images":                       "TestAccDataSourceImages_list",
	"datasource/regions":                      "TestAccDataSourceRegions_list",
	"datasource/subnet":                       "TestAccDataSourceSubnet_byID",
	"datasource/vpc":                          "TestAccDataSourceVPC_byName",
	"resource/bucket":                         "TestAccBucket_basic",
	"resource/bucket_cors_configuration":      "TestAccBucketCORSConfiguration_basic",
	"resource/bucket_lifecycle_configuration": "TestAccBucketLifecycleConfiguration_basic",
	"resource/s3_credential":                  "TestAccS3Credential_basic",
	"resource/security_group":                 "TestAccSecurityGroup_basic",
	"resource/security_group_rule":            "TestAccSecurityGroupRule_basic",
	"resource/snapshot":                       "TestAccSnapshot_basic",
	"resource/ssh_key":                        "TestAccSSHKey_basic",
	"resource/subnet":                         "TestAccSubnet_basic",
	"resource/volume":                         "TestAccVolume_basic",
	"resource/vpc":                            "TestAccVPC_basic",
	"resource/vpc_route":                      "TestAccVPCRoute_basic",
}

const (
	// parallel is how many packages run at once; the tenant's quota bounds it.
	parallel = 4
	// keyExpiryMargin leaves time to renew a 30-day key before runs start failing on it.
	keyExpiryMargin = 10 * 24 * time.Hour
	sweepTimeout    = 5 * time.Minute
	testTimeout     = 15 * time.Minute
	// runTimeout ends the run here, with a result, before the Job that runs it is stopped without one.
	runTimeout = 40 * time.Minute
)

func main() {
	if slices.Equal(os.Args[1:], []string{"-packages"}) { // the image build's list of what to compile
		for _, pkg := range packages() {
			fmt.Println(pkg)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	problems := run(ctx, time.Now())
	cancel()
	stop()

	result := fmt.Sprintf("%d of %d tests passed", len(liveTests), len(liveTests))
	if len(problems) > 0 {
		result = strings.Join(problems, "; ")
	}
	fmt.Println("RESULT:", result)
	if path := os.Getenv("TERMINATION_LOG"); path != "" {
		if err := os.WriteFile(path, []byte(result), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "writing the result:", err)
		}
	}
	if len(problems) > 0 {
		os.Exit(1)
	}
}

func packages() []string {
	pkgs := make([]string, 0, len(liveTests))
	for pkg := range liveTests {
		pkgs = append(pkgs, pkg)
	}
	slices.Sort(pkgs)
	return pkgs
}

// binary is the test binary's file name: resource/vpc and datasource/vpc would
// both compile to vpc.test.
func binary(pkg string) string {
	return strings.ReplaceAll(pkg, "/", "-") + ".test"
}

// run returns what is wrong, most useful first; empty means everything passed.
func run(ctx context.Context, now time.Time) []string {
	if os.Getenv("FROSTMOLN_ACC_OFFLINE") != "" {
		return []string{"FROSTMOLN_ACC_OFFLINE is set, which skips the live tests"}
	}
	var problems []string
	if p := keyExpiryProblem(os.Getenv("FROSTMOLN_API_KEY_EXPIRES_AT"), now); p != "" {
		problems = append(problems, p)
	}
	c := client.NewClient(os.Getenv("FROSTMOLN_API_ENDPOINT"), os.Getenv("FROSTMOLN_API_KEY"))
	if err := c.Configure(ctx); err != nil {
		fmt.Printf("signing in: %.500q\n", err)
		return append(problems, "the API refused the key or did not answer; no test ran")
	}
	if left := sweep(ctx, c, 30*time.Second, sweepTimeout); len(left) > 0 {
		problems = append(problems, "leftovers of an earlier run not removed: "+strings.Join(left, ", "))
	}
	if failed := runTests(ctx, os.Getenv("TEST_DIR")); len(failed) > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d tests passed, not passed: %s",
			len(liveTests)-len(failed), len(liveTests), strings.Join(failed, ", ")))
		if ctx.Err() != nil {
			problems = append([]string{"stopped before the end"}, problems...)
		}
	}
	return problems
}

func keyExpiryProblem(expiresAt string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return "the API key's expiry is not known"
	}
	if t.Sub(now) < keyExpiryMargin {
		return "renew the API key, it expires " + t.UTC().Format(time.DateOnly)
	}
	return ""
}

// collections are the tenant lists the tests create resources in, dependants
// first: the JSON field the list answers in, and the item field its delete path
// takes. Volume snapshots have no tenant-wide list; deleting the volume deletes them.
var collections = []struct{ path, field, key string }{
	{"volumes", "volumes", "id"},
	{"security-groups", "securityGroups", "id"},
	{"subnets", "subnets", "id"},
	{"vpcs", "vpcs", "id"},
	{"sshkeys", "keys", "name"},
	{"buckets", "buckets", "name"},
	{"credentials", "credentials", "accessKeyId"},
}

// leftovers lists the delete paths of a collection's acctest-* resources.
func leftovers(ctx context.Context, c *client.Client, path, field, key string) ([]string, error) {
	resp, err := c.Get(ctx, c.TenantPath("/"+path), nil)
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", path, err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		return nil, fmt.Errorf("listing %s: %w", path, err)
	}
	raw, ok := body[field]
	if !ok { // a renamed field must not read as an empty tenant
		return nil, fmt.Errorf("listing %s: the answer has no %q", path, field)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("listing %s: %w", path, err)
	}
	var found []string
	for _, it := range items {
		if name, _ := it["name"].(string); !strings.HasPrefix(name, "acctest-") {
			continue
		}
		id, _ := it[key].(string)
		// The client cleans the path: "" and ".." would delete the collection or its parent.
		if id == "" || id == "." || id == ".." || url.PathEscape(id) != id {
			return nil, fmt.Errorf("listing %s: unusable %s %q", path, key, id)
		}
		found = append(found, "/"+path+"/"+id)
	}
	return found, nil
}

// sweep deletes every acctest-* resource and repeats until none is listed.
// Repeating is what handles the asynchronous deletes, the ones refused while a
// dependant still exists, and a list that failed, so errors are only logged. It
// returns the collections that the last full pass did not see empty: what a pass
// cut short by the timeout did not reach counts only if it was the first.
func sweep(ctx context.Context, c *client.Client, interval, timeout time.Duration) []string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last []string
	for {
		var left []string
		for _, col := range collections {
			paths, err := leftovers(ctx, c, col.path, col.field, col.key)
			if err != nil {
				fmt.Printf("%.500q\n", err)
				if ctx.Err() != nil && last != nil {
					return last
				}
			}
			if err != nil || len(paths) > 0 {
				left = append(left, col.path)
			}
			for _, p := range paths {
				q := url.Values{}
				if col.path == "vpcs" { // its other subnets need not be named acctest-*
					q.Set("force", "true")
				}
				_, err := c.DeleteWithQuery(ctx, c.TenantPath(p), q)
				fmt.Printf("leftover %s: delete: %.500q\n", p, fmt.Sprint(err))
			}
		}
		if len(left) == 0 {
			return nil
		}
		last = left
		select {
		case <-ctx.Done():
			return left
		case <-time.After(interval):
		}
	}
}

var passLine = regexp.MustCompile(`(?m)^--- PASS: (\S+) `)

// runTests runs every live test and returns the names of those that did not
// pass: failed, skipped, missing from the binary, or never reached.
func runTests(ctx context.Context, dir string) []string {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []string
		slots  = make(chan struct{}, parallel)
	)
	for _, pkg := range packages() {
		name := liveTests[pkg]
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			out, err := runTest(ctx, filepath.Join(dir, binary(pkg)), name)
			mu.Lock()
			defer mu.Unlock()
			fmt.Printf("=== %s (error: %v)\n%s\n", pkg, err, out)
			m := passLine.FindSubmatch(out)
			if err != nil || m == nil || string(m[1]) != name {
				failed = append(failed, name)
			}
		})
	}
	wg.Wait()
	slices.Sort(failed)
	return failed
}

func runTest(ctx context.Context, bin, name string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, "-test.v", "-test.count=1",
		"-test.timeout="+testTimeout.String(), "-test.run=^"+name+"$")
	// Its own empty directory: the test framework reads the one it starts in, and
	// fails if another test removes something there meanwhile.
	dir, err := os.MkdirTemp("", "live-acceptance-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd.Dir = dir
	// A stopped test cannot clean up after itself: the provider runs inside it. The
	// next run's sweep does. WaitDelay: its Terraform child may still hold the output open.
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	return out.Bytes(), err
}
