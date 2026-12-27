// Package acctest provides shared helpers for acceptance tests.
package acctest

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/clicreds"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/provider"
)

// TestAccProtoV6ProviderFactories is the standard map of provider factories
// used by all acceptance tests.
var TestAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"frostmoln": providerserver.NewProtocol6WithError(provider.New("test")()),
}

// TestAccPreCheck validates that required environment variables are set.
//
// FROSTMOLN_ACC_OFFLINE=1 skips every test that calls it, leaving the ones that
// bring their own fake API: that is what CI runs on a PR. It is explicit, so a
// live run that lost its endpoint or key fails instead of skipping green.
func TestAccPreCheck(t *testing.T) {
	t.Helper()

	if os.Getenv("FROSTMOLN_ACC_OFFLINE") == "1" {
		t.Skip("SKIPPING live acceptance test: FROSTMOLN_ACC_OFFLINE=1")
	}
	if os.Getenv("FROSTMOLN_API_ENDPOINT") == "" {
		t.Fatal("FROSTMOLN_API_ENDPOINT must be set for acceptance tests")
	}
	if os.Getenv("FROSTMOLN_API_KEY") == "" {
		t.Fatal("FROSTMOLN_API_KEY must be set for acceptance tests")
	}
}

// TestAccPreCheckSession is TestAccPreCheck for tests that need a signed-in user, not an API
// key: FROSTMOLN_CLI_CONFIG names the config file of an `fm auth login` session.
func TestAccPreCheckSession(t *testing.T) {
	t.Helper()

	if os.Getenv("FROSTMOLN_ACC_OFFLINE") == "1" {
		t.Skip("SKIPPING live acceptance test: FROSTMOLN_ACC_OFFLINE=1")
	}
	if os.Getenv("FROSTMOLN_CLI_CONFIG") == "" {
		t.Fatal("FROSTMOLN_CLI_CONFIG must name an fm CLI config with a login session: an API key cannot manage API keys")
	}
	if os.Getenv("FROSTMOLN_API_KEY") != "" {
		t.Fatal("FROSTMOLN_API_KEY must not be set: the provider would use it instead of the session")
	}
}

// TestAccPreCheckKubernetes gates the managed-K8s acceptance tests. They boot
// real (billed) cluster VMs, so they need an explicit opt-in:
// FROSTMOLN_TEST_KUBERNETES=1. Without it they always skip — a live
// acceptance run must never create a cluster by accident.
//
// There is deliberately NO 403 probe. The `kubernetes` entitlement was retired
// on 2026-09-23 (managed Kubernetes is GA), and an opted-in run whose API key
// lacks the kubernetes/network scopes must FAIL, not skip green.
func TestAccPreCheckKubernetes(t *testing.T) {
	t.Helper()
	TestAccPreCheck(t)

	if os.Getenv("FROSTMOLN_TEST_KUBERNETES") != "1" {
		t.Skip("SKIPPING managed-K8s acceptance test: set FROSTMOLN_TEST_KUBERNETES=1 to opt in " +
			"(these tests create real, billed Kubernetes clusters)")
	}
}

// RandomName generates a unique name for acceptance test resources.
func RandomName(prefix string) string {
	return fmt.Sprintf("acctest-%s-%s", prefix, acctest.RandStringFromCharSet(8, acctest.CharSetAlphaNum))
}

// TestClient returns a configured API client using environment variables: the
// API key, or without one the session TestAccPreCheckSession asks for.
// Useful for out-of-band verification in acceptance tests.
func TestClient() (*client.Client, error) {
	endpoint := os.Getenv("FROSTMOLN_API_ENDPOINT")
	apiKey := os.Getenv("FROSTMOLN_API_KEY")
	if path := os.Getenv("FROSTMOLN_CLI_CONFIG"); apiKey == "" && path != "" {
		c, err := client.NewSessionClient(clicreds.Options{Path: path})
		if err != nil {
			return nil, err
		}
		if err := c.Configure(context.Background()); err != nil {
			return nil, fmt.Errorf("failed to configure test client: %w", err)
		}
		return c, nil
	}
	if endpoint == "" || apiKey == "" {
		return nil, fmt.Errorf("FROSTMOLN_API_ENDPOINT and FROSTMOLN_API_KEY must be set")
	}

	c := client.NewClient(endpoint, apiKey)
	if err := c.Configure(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to configure test client: %w", err)
	}
	return c, nil
}

// CheckDestroyByTenantPath returns a TestCheckFunc that verifies a resource
// has been destroyed by checking for a 404 response on the tenant-scoped path.
func CheckDestroyByTenantPath(resourceType, subpath string) func(*terraform.State) error {
	return func(s *terraform.State) error {
		c, err := TestClient()
		if err != nil {
			return err
		}

		for _, rs := range s.RootModule().Resources {
			if rs.Type != resourceType {
				continue
			}

			_, err := c.Get(context.Background(), c.TenantPath(subpath+"/"+rs.Primary.ID), nil)
			if err == nil {
				return fmt.Errorf("resource %s (%s) still exists", resourceType, rs.Primary.ID)
			}
			if !client.IsNotFound(err) {
				return fmt.Errorf("unexpected error checking %s (%s): %s", resourceType, rs.Primary.ID, err)
			}
		}
		return nil
	}
}

// CheckDestroyByUserPath returns a TestCheckFunc that verifies a user-scoped
// resource has been destroyed.
func CheckDestroyByUserPath(resourceType, subpath string) func(*terraform.State) error {
	return func(s *terraform.State) error {
		c, err := TestClient()
		if err != nil {
			return err
		}

		for _, rs := range s.RootModule().Resources {
			if rs.Type != resourceType {
				continue
			}

			_, err := c.Get(context.Background(), c.UserPath(subpath+"/"+rs.Primary.ID), nil)
			if err == nil {
				return fmt.Errorf("resource %s (%s) still exists", resourceType, rs.Primary.ID)
			}
			if !client.IsNotFound(err) {
				return fmt.Errorf("unexpected error checking %s (%s): %s", resourceType, rs.Primary.ID, err)
			}
		}
		return nil
	}
}

// TestImageName returns the image name to use in acceptance tests.
func TestImageName() string {
	if v := os.Getenv("FROSTMOLN_TEST_IMAGE_NAME"); v != "" {
		return v
	}
	return "Ubuntu 24.04"
}

// TestFlavorName returns the flavor name to use in acceptance tests.
func TestFlavorName() string {
	if v := os.Getenv("FROSTMOLN_TEST_FLAVOR_NAME"); v != "" {
		return v
	}
	return "gp1.small"
}
