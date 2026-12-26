package snapshot_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/acctest"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
)

func TestAccSnapshot_basic(t *testing.T) {
	volumeName := acctest.RandomName("snapvol")
	snapshotName := acctest.RandomName("snap")
	resourceName := "frostmoln_snapshot.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.TestAccPreCheck(t) },
		ProtoV6ProviderFactories: acctest.TestAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckSnapshotDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccSnapshotConfig(volumeName, snapshotName),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(resourceName, "id"),
					resource.TestCheckResourceAttr(resourceName, "name", snapshotName),
					resource.TestCheckResourceAttrPair(resourceName, "volume_id", "frostmoln_volume.test", "id"),
				),
			},
		},
	})
}

// A snapshot is addressed under its volume.
func testAccCheckSnapshotDestroy(s *terraform.State) error {
	c, err := acctest.TestClient()
	if err != nil {
		return err
	}
	for _, rs := range s.RootModule().Resources {
		if rs.Type != "frostmoln_snapshot" {
			continue
		}
		_, err := c.Get(context.Background(), c.TenantPath("/volumes/"+rs.Primary.Attributes["volume_id"]+"/snapshots/"+rs.Primary.ID), nil)
		if err == nil {
			return fmt.Errorf("snapshot %s still exists", rs.Primary.ID)
		}
		if !client.IsNotFound(err) {
			return fmt.Errorf("unexpected error checking snapshot %s: %w", rs.Primary.ID, err)
		}
	}
	return nil
}

func testAccSnapshotConfig(volumeName, snapshotName string) string {
	return fmt.Sprintf(`
resource "frostmoln_volume" "test" {
  name    = %q
  size_gb = 10
}

resource "frostmoln_snapshot" "test" {
  name      = %q
  volume_id = frostmoln_volume.test.id
}
`, volumeName, snapshotName)
}
