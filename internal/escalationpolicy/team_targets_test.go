package escalationpolicy

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/spikehq/terraform-provider-spike/internal/acctest"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

// Team targets, and the team rules Spike applies to every person target.

// teamTargetBody pages the whole team in one step and Ben in the next.
func teamTargetBody(teamTargetID string) string {
	return fmt.Sprintf(`
  name  = "Platform everyone"
  steps = [
    { escalate_after_minutes = 5, targets = [{ via = "push-notification", team_id = %q }] },
    { targets = [{ via = "sms", user_id = %q }] },
  ]
`, teamTargetID, spiketest.BenUserID)
}

func TestEscalationPolicyPagesEveryoneInItsOwnTeam(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config: policyConfig(server, teamTargetBody(spiketest.PlatformTeamID)),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue(policyAddress, targetPath(0, 0).AtMapKey("team_id"),
						knownvalue.StringExact(spiketest.PlatformTeamID)),
					statecheck.ExpectKnownValue(policyAddress, targetPath(0, 0).AtMapKey("user_id"), knownvalue.Null()),
					statecheck.ExpectKnownValue(policyAddress, targetPath(1, 0).AtMapKey("team_id"), knownvalue.Null()),
				},
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: func(state *terraform.State) error {
					policyID, err := policyIDIn(state, policyAddress)
					if err != nil {
						return err
					}
					team, isObject := fake.storedAlarm(t, policyID, 0, 0)["team"].(map[string]any)
					if !isObject || team["id"] != spiketest.PlatformTeamID || team["value"] != "Platform" {
						return fmt.Errorf("want the alarm stored as team {id, value}, got %v", team)
					}
					return nil
				},
			},
			{
				ResourceName:      policyAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
		},
	})
}

func TestEscalationPolicyRefusesAtPlanTheTargetsSpikeWouldRefuse(t *testing.T) {
	server := spiketest.New(t)
	newFakeEscalationAPI(t, server)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		Steps: []resource.TestStep{
			{
				// The policy is created in Platform, so it may not alert Payments.
				Config:      policyConfig(server, teamTargetBody(spiketest.PaymentsTeamID)),
				ExpectError: acctest.ErrorText("Team is not the policy's team", "page its on-call schedule"),
			},
			{
				Config:      policyConfig(server, teamTargetBody(spiketest.ForeignTeamID)),
				ExpectError: acctest.ErrorText("Unknown team"),
			},
			{
				// Ada is not in Payments, and Payments is the only team a new
				// policy belongs to.
				Config: policyConfig(server, `
  name    = "Payments primary"
  team_id = "`+spiketest.PaymentsTeamID+`"
  steps   = [{ targets = [{ via = "sms", user_id = "`+spiketest.AdaUserID+`" }] }]
`),
				ExpectError: acctest.ErrorText("User is not in the policy's team", "Ada Lovelace"),
			},
		},
	})

	if creates := server.RequestsTo("POST", "/escalations/create"); len(creates) != 0 {
		t.Errorf("targets Spike refuses must be caught at plan time; saw %d creates", len(creates))
	}
}

func TestEscalationPolicyExplainsSpikesRefusalOnTheTarget(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	fake.maxTeamMembers = 1 // Platform has two active members

	paymentsPolicy := func(extraTarget string) string {
		return policyConfig(server, `
  name    = "Payments primary"
  team_id = "`+spiketest.PaymentsTeamID+`"
  steps   = [{ targets = [
    { via = "sms", user_id = "`+spiketest.BenUserID+`" },
    `+extraTarget+`
  ] }]
`)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				// Only Spike knows how many active members a team has.
				Config: policyConfig(server, `
  name  = "Platform everyone"
  steps = [{ targets = [{ via = "sms", team_id = "`+spiketest.PlatformTeamID+`" }] }]
`),
				ExpectError: acctest.ErrorText("Team too large for this via", "at most 1", "push-notification or email"),
			},
			{
				Config:      paymentsPolicy(`{ via = "phone", oncall_schedule_id = "64c000000000000000000077" }`),
				ExpectError: acctest.ErrorText("On-call schedule not found", "private team"),
			},
			{
				Config: paymentsPolicy(`{ via = "email", user_id = "` + spiketest.BenUserID + `" }`),
			},
			{
				// An update that does not move the policy leaves its teams to
				// Spike, which refuses Ada: she is not in Payments.
				Config:      paymentsPolicy(`{ via = "email", user_id = "` + spiketest.AdaUserID + `" }`),
				ExpectError: acctest.ErrorText("User is not in the policy's team", "Ada Lovelace"),
			},
		},
	})
}

func TestEscalationPolicyKeepsPagingPeopleItAlreadyPagedFromAnotherTeam(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	// Saved before Spike checked teams: Payments paging Ada, who is not in it.
	policyID := fake.seedPolicy(t, fakePolicy{Name: "Legacy", TeamIDs: []string{spiketest.PaymentsTeamID}},
		`[[{"via":"sms","user":{"id":"`+spiketest.AdaUserID+`","value":"Ada Lovelace"}}]]`)

	config := func(name string) string {
		return policyConfig(server, `
  name    = "`+name+`"
  team_id = "`+spiketest.PaymentsTeamID+`"
  steps   = [{ targets = [{ via = "sms", user_id = "`+spiketest.AdaUserID+`" }] }]
`)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: acctest.Factories(testCatalog),
		CheckDestroy:             everyPolicyArchived(fake),
		Steps: []resource.TestStep{
			{
				Config:             config("Legacy"),
				ResourceName:       policyAddress,
				ImportState:        true,
				ImportStateId:      policyID,
				ImportStatePersist: true,
			},
			{
				Config: config("Legacy, renamed"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(policyAddress, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}
