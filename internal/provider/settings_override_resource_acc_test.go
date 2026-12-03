package provider

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// TestAccSettingsOverrideResource exercises create, update, import and destroy against a live
// control plane.
//
// The override is written at project scope on a project the test creates, so no existing
// project's runs are redirected. `default_queue` is not covered: the service only accepts a
// queue that exists, and a queue cannot be deleted without draining it first.
func TestAccSettingsOverrideResource(t *testing.T) {
	projectName := fmt.Sprintf("tf-acc-settings-%06d", rand.Intn(1000000))

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccSettingsOverrideConfig(projectName, `
  run_base_dir    = "s3://tf-acc-settings/meta"
  raw_data_path   = "s3://tf-acc-settings/raw"
  service_account = "tf-acc-runner"
`),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_settings_override.test", "scope", "PROJECT"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "domain", "development"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "project", projectName),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "run_base_dir", "s3://tf-acc-settings/meta"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "raw_data_path", "s3://tf-acc-settings/raw"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "service_account", "tf-acc-runner"),
				),
			},
			// Change one attribute and drop another: the dropped one goes back to inheriting.
			{
				Config: testAccSettingsOverrideConfig(projectName, `
  run_base_dir    = "s3://tf-acc-settings/meta"
  service_account = "tf-acc-runner-2"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("unionai_settings_override.test", plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_settings_override.test", "run_base_dir", "s3://tf-acc-settings/meta"),
					resource.TestCheckNoResourceAttr("unionai_settings_override.test", "raw_data_path"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "service_account", "tf-acc-runner-2"),
				),
			},
			{
				ResourceName: "unionai_settings_override.test",
				ImportState:  true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					return s.RootModule().Resources["unionai_settings_override.test"].Primary.ID, nil
				},
				ImportStateVerify: true,
			},
		},
	})
}

func testAccSettingsOverrideConfig(projectName, attributes string) string {
	return fmt.Sprintf(`
provider "unionai" {}

resource "unionai_project" "test" {
  name        = %[1]q
  description = "Acceptance test project"
}

resource "unionai_settings_override" "test" {
  domain  = "development"
  project = unionai_project.test.name
%[2]s}
`, projectName, attributes)
}
