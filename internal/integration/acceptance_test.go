package integration

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/escalationpolicy"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/service"
	"github.com/spikehq/terraform-provider-spike/internal/user"
)

// liveCatalog serves the integration together with the resources it points
// at, so the live test creates its own service and escalation policy instead
// of depending on fixtures that happen to exist in the target organisation.
var liveCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{NewResource, service.NewResource, escalationpolicy.NewResource},
	DataSources: []func() datasource.DataSource{user.NewDataSource},
}

// liveDependencies creates the service and escalation policy the integration
// under test routes to.
func liveDependencies(name, responderEmail string) string {
	return fmt.Sprintf(`
data "spike_user" "responder" {
  email = %q
}

resource "spike_service" "acceptance" {
  name = "%s-service"
}

resource "spike_escalation_policy" "acceptance" {
  name  = "%s-policy"
  steps = [{ targets = [{ via = "email", user_id = data.spike_user.responder.id }] }]
}
`, responderEmail, name, name)
}

// TestAccIntegration runs create, import, update and destroy against a real
// Spike API. Point it at a local stack: disabling, enabling and archiving an
// integration email the escalation policy's responders, the org's admins and
// the team. The service and escalation policy it routes to are created and
// archived in the same run.
func TestAccIntegration(t *testing.T) {
	name := acctest.RandomName("integration")
	var responderEmail string

	config := func(arguments map[string]string) string {
		merged := map[string]string{
			"name":                 fmt.Sprintf("%q", name),
			"service_id":           "spike_service.acceptance.id",
			"escalation_policy_id": "spike_escalation_policy.acceptance.id",
		}
		for argument, value := range arguments {
			merged[argument] = value
		}
		return acctest.LiveProviderBlock + liveDependencies(name, responderEmail) + alertsBlock(merged)
	}

	resource.Test(t, resource.TestCase{
		PreCheck: func() {
			acctest.PreCheckLive(t)
			responderEmail = acctest.LiveMemberEmail(t)
		},
		ProtoV6ProviderFactories: acctest.Factories(liveCatalog),
		CheckDestroy:             checkLiveIntegrationsArchived(t),
		Steps: []resource.TestStep{
			{
				Config: config(map[string]string{
					"description":                  `"Created by the Terraform provider acceptance test"`,
					"ack_timeout_minutes":          `30`,
					"auto_resolve":                 `{ after = 4, unit = "hours" }`,
					"disable_incident_suppression": `true`,
					"enabled":                      `false`,
				}),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("team_id"),
						knownvalue.StringExact(acctest.LiveTeamID())),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("type_name"), knownvalue.StringExact("Webhook")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("webhook_url"),
						knownvalue.StringRegexp(regexp.MustCompile(`/[0-9a-f]{20}/push-events$`))),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("disable_incident_suppression"), knownvalue.Bool(true)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(false)),
				},
			},
			{
				ResourceName:      alertsAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: config(map[string]string{
					"name":                fmt.Sprintf("%q", name+"-renamed"),
					"ack_timeout_minutes": `45`,
					"enabled":             `true`,
				}),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(alertsAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("name"), knownvalue.StringExact(name+"-renamed")),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("ack_timeout_minutes"), knownvalue.Int64Exact(45)),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("auto_resolve"), knownvalue.Null()),
					statecheck.ExpectKnownValue(alertsAddress, tfjsonpath.New("enabled"), knownvalue.Bool(true)),
				},
			},
		},
	})
}

// checkLiveIntegrationsArchived confirms every integration the test created
// now reads as gone (the read route hides archived integrations).
func checkLiveIntegrationsArchived(t *testing.T) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		api := integrationAPI{client: acctest.LiveClient(t)}
		for _, resourceState := range state.RootModule().Resources {
			if resourceState.Type != "spike_integration" {
				continue
			}
			_, found, err := api.get(acctest.LiveContext(), resourceState.Primary.ID)
			if err != nil {
				return fmt.Errorf("checking integration %s: %w", resourceState.Primary.ID, err)
			}
			if found {
				return fmt.Errorf("integration %s is still active after destroy", resourceState.Primary.ID)
			}
		}
		return nil
	}
}
