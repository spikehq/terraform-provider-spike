package escalationpolicy

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestSchemaIsValid(t *testing.T) {
	var response resource.SchemaResponse
	NewResource().Schema(context.Background(), resource.SchemaRequest{}, &response)
	if diagnostics := response.Schema.ValidateImplementation(context.Background()); diagnostics.HasError() {
		t.Fatalf("schema is invalid: %v", diagnostics)
	}
}

func TestValidateTargetEnforcesTheShapeOfEachVia(t *testing.T) {
	cases := []struct {
		name string
		// target is checked as is.
		target targetModel
		// expectedErrors are fragments, one per expected error, in order.
		expectedErrors []string
	}{
		{name: "sms to a user", target: newTarget(viaSMS, map[string]string{"user_id": testUserID})},
		{name: "phone to a schedule", target: newTarget(viaPhone, map[string]string{"oncall_schedule_id": testScheduleID})},
		{name: "push to a team", target: newTarget(viaPushNotification, map[string]string{"team_id": testTeamID})},
		{
			name:           "email to a team and a user",
			target:         newTarget(viaEmail, map[string]string{"team_id": testTeamID, "user_id": testUserID}),
			expectedErrors: []string{"exactly one of user_id, oncall_schedule_id or team_id"},
		},
		{
			name:           "slack to a team",
			target:         newTarget(viaSlack, map[string]string{"channel_id": "C0123", "team_id": testTeamID}),
			expectedErrors: []string{`team_id cannot be set on a target with via = "slack"`},
		},
		{
			name:           "sms to nobody",
			target:         newTarget(viaSMS, nil),
			expectedErrors: []string{"exactly one of user_id, oncall_schedule_id or team_id"},
		},
		{
			name:           "sms to a user and a schedule",
			target:         newTarget(viaSMS, map[string]string{"user_id": testUserID, "oncall_schedule_id": testScheduleID}),
			expectedErrors: []string{"exactly one of user_id, oncall_schedule_id or team_id"},
		},
		{
			name:           "email with a channel",
			target:         newTarget(viaEmail, map[string]string{"user_id": testUserID, "channel_id": "C0123"}),
			expectedErrors: []string{`channel_id cannot be set on a target with via = "email"`},
		},
		{
			name:   "slack with every optional attribute",
			target: newTarget(viaSlack, map[string]string{"channel_id": "C0123", "channel_name": "#ops", "mention": "here", "mention_name": "@here"}),
		},
		{
			name:           "slack without a channel",
			target:         newTarget(viaSlack, map[string]string{"mention": "here"}),
			expectedErrors: []string{"needs channel_id"},
		},
		{
			name:           "slack with a user",
			target:         newTarget(viaSlack, map[string]string{"channel_id": "C0123", "user_id": testUserID}),
			expectedErrors: []string{`user_id cannot be set on a target with via = "slack"`},
		},
		{
			name:           "slack label repeating the id",
			target:         newTarget(viaSlack, map[string]string{"channel_id": "C0123", "channel_name": "C0123"}),
			expectedErrors: []string{"cannot repeat the channel id"},
		},
		{
			name:           "slack mention label repeating the mention",
			target:         newTarget(viaSlack, map[string]string{"channel_id": "C0123", "mention": "here", "mention_name": "here"}),
			expectedErrors: []string{"cannot repeat mention"},
		},
		{
			name:           "slack mention label without a mention",
			target:         newTarget(viaSlack, map[string]string{"channel_id": "C0123", "mention_name": "@here"}),
			expectedErrors: []string{"needs mention"},
		},
		{name: "msteams channel", target: newTarget(viaMSTeams, map[string]string{"channel_id": "19:a@thread.tacv2"})},
		{
			name:   "msteams webhook",
			target: newTarget(viaMSTeams, map[string]string{"webhook_url": teamsWebhook, "channel_name": "Ops"}),
		},
		{
			name:           "msteams channel and webhook",
			target:         newTarget(viaMSTeams, map[string]string{"channel_id": "19:a", "webhook_url": teamsWebhook, "channel_name": "Ops"}),
			expectedErrors: []string{"exactly one of channel_id or webhook_url"},
		},
		{
			name:           "msteams webhook URL in channel_id",
			target:         newTarget(viaMSTeams, map[string]string{"channel_id": teamsWebhook}),
			expectedErrors: []string{"incoming webhook"},
		},
		{
			name:           "msteams webhook without a label",
			target:         newTarget(viaMSTeams, map[string]string{"webhook_url": teamsWebhook}),
			expectedErrors: []string{"needs channel_name"},
		},
		{
			name:           "msteams mention",
			target:         newTarget(viaMSTeams, map[string]string{"channel_id": "19:a", "mention": "here"}),
			expectedErrors: []string{`mention cannot be set on a target with via = "msteams"`},
		},
		{
			name:   "discord webhook",
			target: newTarget(viaDiscord, map[string]string{"webhook_url": discordWebhook, "channel_name": "#incidents"}),
		},
		{
			name:           "discord without a label",
			target:         newTarget(viaDiscord, map[string]string{"webhook_url": discordWebhook}),
			expectedErrors: []string{"needs channel_name"},
		},
		{
			name:           "discord labelled with its secret URL",
			target:         newTarget(viaDiscord, map[string]string{"webhook_url": discordWebhook, "channel_name": discordWebhook}),
			expectedErrors: []string{"cannot repeat the channel id or webhook URL"},
		},
		{
			name:           "discord with a channel id",
			target:         newTarget(viaDiscord, map[string]string{"channel_id": "123", "webhook_url": discordWebhook, "channel_name": "x"}),
			expectedErrors: []string{`channel_id cannot be set on a target with via = "discord"`},
		},
		{
			name: "unknown values are checked later",
			target: func() targetModel {
				target := newTarget(viaSMS, map[string]string{"oncall_schedule_id": testScheduleID})
				target.UserID = types.StringUnknown()
				return target
			}(),
		},
		{name: "unsupported via is left to the OneOf validator", target: newTarget("pager", nil)},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			validateTarget(testCase.target, path.Root("steps").AtListIndex(0).AtName("targets").AtListIndex(0), &diagnostics)

			errors := diagnostics.Errors()
			if len(errors) != len(testCase.expectedErrors) {
				t.Fatalf("got %d errors, want %d: %v", len(errors), len(testCase.expectedErrors), errors)
			}
			for index, fragment := range testCase.expectedErrors {
				if detail := errors[index].Detail(); !strings.Contains(detail, fragment) {
					t.Errorf("error %d is %q, want it to mention %q", index, detail, fragment)
				}
			}
		})
	}
}
