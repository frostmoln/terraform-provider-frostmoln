package vpc_test

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/acctest"
)

func TestAccVPC_basic(t *testing.T) {
	name := acctest.RandomName("vpc")
	nameUpdated := acctest.RandomName("vpc")
	resourceName := "frostmoln_vpc.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.TestAccPreCheck(t) },
		ProtoV6ProviderFactories: acctest.TestAccProtoV6ProviderFactories,
		CheckDestroy:             acctest.CheckDestroyByTenantPath("frostmoln_vpc", "/vpcs"),
		Steps: []resource.TestStep{
			{
				Config: testAccVPCConfig(name),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttr(resourceName, "name", name),
					resource.TestCheckResourceAttr(resourceName, "cidr", "10.100.0.0/16"),
					resource.TestCheckResourceAttrSet(resourceName, "status"),
				),
			},
			{
				Config: testAccVPCConfig(nameUpdated),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttr(resourceName, "name", nameUpdated),
					resource.TestCheckResourceAttr(resourceName, "cidr", "10.100.0.0/16"),
					resource.TestCheckResourceAttrSet(resourceName, "status"),
				),
			},
			{
				ResourceName:      resourceName,
				ImportState:       true,
				ImportStateVerify: true,
				// enable_dns_hostnames is retired: null when unset, true on
				// import. updated_at is more precise in the write response than
				// in a later read.
				ImportStateVerifyIgnore: []string{"enable_dns_hostnames", "updated_at"},
			},
		},
	})
}

func testAccVPCConfig(name string) string {
	return fmt.Sprintf(`
resource "frostmoln_vpc" "test" {
  name = %q
  cidr = "10.100.0.0/16"
}
`, name)
}
