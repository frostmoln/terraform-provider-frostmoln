package public_ip_test

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/acctest"
)

func TestAccPublicIP_basic(t *testing.T) {
	resourceName := "frostmoln_public_ip.test"
	tag := acctest.RandomName("public-ip")

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.TestAccPreCheck(t) },
		ProtoV6ProviderFactories: acctest.TestAccProtoV6ProviderFactories,
		CheckDestroy:             acctest.CheckDestroyByTenantPath("frostmoln_public_ip", "/public-ips"),
		Steps: []resource.TestStep{
			{
				Config: testAccPublicIPConfig(tag),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttrSet(resourceName, "address"),
					resource.TestCheckResourceAttr(resourceName, "status", "available"),
					resource.TestCheckResourceAttr(resourceName, "tags.acctest", tag),
				),
			},
			{
				ResourceName:      resourceName,
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

// A public IP has no name, so cmd/live-acceptance finds a leftover by this tag.
func testAccPublicIPConfig(tag string) string {
	return fmt.Sprintf(`
resource "frostmoln_public_ip" "test" {
  tags = {
    acctest = %q
  }
}
`, tag)
}
