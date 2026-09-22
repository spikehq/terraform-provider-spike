package escalationpolicy

import (
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
	"github.com/spikehq/terraform-provider-spike/internal/user"
)

// liveCatalog adds spike_user so the live test can target a real member.
var liveCatalog = provider.Catalog{
	Resources:   []func() frameworkresource.Resource{NewResource},
	DataSources: []func() datasource.DataSource{NewDataSource, user.NewDataSource},
}

const liveAddress = "spike_escalation_policy.test"

// TestAccEscalationPolicy_lifecycle creates, imports, updates, clears and
// destroys a policy against a real Spike API. It emails the organisation's
// admins and the targeted member on create and archive.
func TestAccEscalationPolicy_lifecycle(t *testing.T) {
	if os.Getenv(resource.EnvTfAcc) == "" {
		t.Skipf("live acceptance test: set %s=1 and the SPIKE_* variables to run it", resource.EnvTfAcc)
	}
	acctest.PreCheckLive(t)
	responderEmail := acctest.LiveMemberEmail(t)
	name := acctest.RandomName("escalation")

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { acctest.PreCheckLive(t) },
		ProtoV6ProviderFactories: acctest.Factories(liveCatalog),
		CheckDestroy:             livePoliciesArchived(t),
		Steps: []resource.TestStep{
			{
				Config: livePolicyConfig(responderEmail, `
  name          = "`+name+`"
  description   = "Created by the Terraform provider's acceptance test"
  delay_minutes = 1
  steps = [
    { escalate_after_minutes = 5, targets = [{ via = "email", user_id = data.spike_user.responder.id }] },
    { targets = [{ via = "sms", user_id = data.spike_user.responder.id }] },
  ]
`),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(liveAddress, tfjsonpath.New("team_id"), knownvalue.StringExact(acctest.LiveTeamID())),
					statecheck.ExpectKnownValue(liveAddress, tfjsonpath.New("steps").AtSliceIndex(0).AtMapKey("escalate_after_minutes"),
						knownvalue.Int64Exact(5)),
					statecheck.CompareValuePairs(liveAddress, tfjsonpath.New("id"),
						"data.spike_escalation_policy.by_name", tfjsonpath.New("id"), compare.ValuesSame()),
				},
			},
			{
				ResourceName:      liveAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config: livePolicyConfig(responderEmail, `
  name        = "`+name+`-renamed"
  description = "Updated by the Terraform provider's acceptance test"
  steps = [
    { escalate_after_minutes = 0, targets = [{ via = "email", user_id = data.spike_user.responder.id }] },
    { escalate_after_minutes = 30, targets = [{ via = "sms", user_id = data.spike_user.responder.id }] },
    { targets = [{ via = "phone", user_id = data.spike_user.responder.id }] },
  ]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(liveAddress, plancheck.ResourceActionUpdate)},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(liveAddress, tfjsonpath.New("steps").AtSliceIndex(0).AtMapKey("escalate_after_minutes"),
						knownvalue.Int64Exact(0)),
					statecheck.ExpectKnownValue(liveAddress, tfjsonpath.New("delay_minutes"), knownvalue.Int64Exact(0)),
				},
			},
			{
				Config: livePolicyConfig(responderEmail, `
  name  = "`+name+`-renamed"
  steps = [{ targets = [{ via = "email", user_id = data.spike_user.responder.id }] }]
`),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(liveAddress, tfjsonpath.New("description"), knownvalue.Null()),
					statecheck.ExpectKnownValue(liveAddress, tfjsonpath.New("steps").AtSliceIndex(0).AtMapKey("escalate_after_minutes"),
						knownvalue.Null()),
				},
			},
		},
	})
}

func livePolicyConfig(responderEmail, policyBody string) string {
	return acctest.LiveProviderBlock + fmt.Sprintf(`
data "spike_user" "responder" {
  email = %q
}

resource "spike_escalation_policy" "test" {
%s
}

data "spike_escalation_policy" "by_name" {
  name = spike_escalation_policy.test.name
}
`, responderEmail, policyBody)
}

// livePoliciesArchived checks that Spike no longer returns any policy the
// test created: GET answers 404 once a policy is archived.
func livePoliciesArchived(t *testing.T) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		api := policyAPI{client: acctest.LiveClient(t)}
		for _, resourceState := range state.RootModule().Resources {
			if resourceState.Type != "spike_escalation_policy" {
				continue
			}
			_, found, err := api.get(acctest.LiveContext(), resourceState.Primary.ID)
			if err != nil {
				return fmt.Errorf("checking escalation policy %s: %w", resourceState.Primary.ID, err)
			}
			if found {
				return fmt.Errorf("escalation policy %s is still active after destroy", resourceState.Primary.ID)
			}
		}
		return nil
	}
}
