package api_key_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/acctest"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
)

func TestAccAPIKey_basic(t *testing.T) {
	name := acctest.RandomName("apikey")
	updatedName := acctest.RandomName("apikey")
	resourceName := "frostmoln_api_key.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.TestAccPreCheckSession(t) },
		ProtoV6ProviderFactories: acctest.TestAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckAPIKeyDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccAPIKeyConfig(name),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttrSet(resourceName, "key"),
					resource.TestCheckResourceAttrSet(resourceName, "key_prefix"),
					resource.TestCheckResourceAttr(resourceName, "name", name),
				),
			},
			{
				Config: testAccAPIKeyConfig(updatedName),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttrSet(resourceName, "key"),
					resource.TestCheckResourceAttrSet(resourceName, "key_prefix"),
					resource.TestCheckResourceAttr(resourceName, "name", updatedName),
				),
			},
			{
				ResourceName:            resourceName,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"key"},
			},
		},
	})
}

// TestAccAPIKey_expiresAtDate proves the write-normalize + readback-preserve
// fix: a bare date is accepted (no 400) and, because the config string is kept
// in state, an immediate re-plan is empty (no "inconsistent result" / drift).
// Unit tests cannot catch this — only TF core enforces plan == state.
func TestAccAPIKey_expiresAtDate(t *testing.T) {
	name := acctest.RandomName("apikey")
	resourceName := "frostmoln_api_key.exp"
	expires := time.Now().UTC().AddDate(0, 0, 30).Format(time.DateOnly)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.TestAccPreCheckSession(t) },
		ProtoV6ProviderFactories: acctest.TestAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckAPIKeyDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccAPIKeyExpiresConfig(name, expires),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttr(resourceName, "expires_at", expires),
				),
			},
			{
				// Re-plan the same config: the normalized wire value must not
				// leak back into state and cause a spurious diff.
				Config:   testAccAPIKeyExpiresConfig(name, expires),
				PlanOnly: true,
			},
			{
				// Import populates state with the canonical RFC3339; the bare
				// date in config must NOT force a replace on the next plan
				// (the semantic-equality plan modifier suppresses it).
				ResourceName:            resourceName,
				ImportState:             true,
				ImportStateVerifyIgnore: []string{"key"},
			},
			{
				Config:   testAccAPIKeyExpiresConfig(name, expires),
				PlanOnly: true,
			},
		},
	})
}

func testAccCheckAPIKeyDestroy(s *terraform.State) error {
	c, err := acctest.TestClient()
	if err != nil {
		return err
	}

	for _, rs := range s.RootModule().Resources {
		if rs.Type != "frostmoln_api_key" {
			continue
		}

		_, err := c.Get(context.Background(), c.TenantPath("/api-keys/"+rs.Primary.ID), nil)
		if err == nil {
			return fmt.Errorf("api key %s still exists", rs.Primary.ID)
		}
		if !client.IsNotFound(err) {
			return fmt.Errorf("unexpected error: %s", err)
		}
	}

	return nil
}

func testAccAPIKeyConfig(name string) string {
	return fmt.Sprintf(`
resource "frostmoln_api_key" "test" {
  name = %q
}
`, name)
}

func testAccAPIKeyExpiresConfig(name, expires string) string {
	return fmt.Sprintf(`
resource "frostmoln_api_key" "exp" {
  name       = %q
  expires_at = %q
}
`, name, expires)
}
