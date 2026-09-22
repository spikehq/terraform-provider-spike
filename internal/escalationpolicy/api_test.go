package escalationpolicy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/spiketest"
)

func newTestAPI(t *testing.T, server *spiketest.Server) policyAPI {
	t.Helper()
	apiClient, err := client.New(client.Config{BaseURL: server.URL, APIKey: spiketest.APIKey})
	if err != nil {
		t.Fatal(err)
	}
	return policyAPI{client: apiClient}
}

// oneSMSToBen is the smallest body Spike accepts.
func oneSMSToBen() policyBody {
	return policyBody{
		Name:  "Checkout",
		Steps: [][]alarmBody{{{Via: viaSMS, User: &targetReference{ID: spiketest.BenUserID}}}},
	}
}

func TestArchiveNamesBlockersWithoutTheirTokens(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	policyID := seedNamed(t, fake, "Checkout", spiketest.PlatformTeamID)
	fake.addIntegration(policyID, "Datadog production")
	fake.addAlertRule(policyID, "Night shift reroute")

	err := newTestAPI(t, server).archive(context.Background(), policyID, spiketest.PlatformTeamID, "")

	var inUse *policyInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected a policyInUseError, got %v", err)
	}
	if strings.Join(inUse.IntegrationNames, ",") != "Datadog production" ||
		strings.Join(inUse.AlertRuleNames, ",") != "Night shift reroute" {
		t.Errorf("unexpected blockers: %+v", inUse)
	}
	message := err.Error() + describePolicyInUse("Checkout", inUse)
	if strings.Contains(message, "secret-token") {
		t.Errorf("an integration token, which is a credential, reached a diagnostic: %s", message)
	}
}

func TestArchiveTreatsNothingLeftToArchiveAsDone(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	api := newTestAPI(t, server)
	policyID := seedNamed(t, fake, "Checkout", spiketest.PlatformTeamID)

	if err := api.archive(context.Background(), policyID, spiketest.PlatformTeamID, ""); err != nil {
		t.Fatalf("first archive: %v", err)
	}
	// 409 "This escalation is already archived", which carries no code.
	if err := api.archive(context.Background(), policyID, spiketest.PlatformTeamID, ""); err != nil {
		t.Errorf("archiving an archived policy must count as done, got %v", err)
	}
	// Spike answers 500, not 400, when the team header is missing.
	if err := api.archive(context.Background(), policyID, "", ""); client.StatusCode(err) != 500 {
		t.Errorf("expected the fake to reproduce the 500 for a missing team, got %v", err)
	}
}

func TestArchiveThroughAnotherTeamIsNotTakenForDone(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	policyID := seedNamed(t, fake, "Checkout", spiketest.PlatformTeamID)

	// Spike's 404 here means "not in that team", not "gone": the policy is active.
	err := newTestAPI(t, server).archive(context.Background(), policyID, spiketest.PaymentsTeamID, "")
	if !errors.Is(err, errPolicyNotInTeam) {
		t.Errorf("expected errPolicyNotInTeam, got %v", err)
	}
	if fake.stored(t, policyID).Archived {
		t.Fatal("the fake archived a policy through a team it is not in")
	}
}

func TestArchiveReportsARejectedReplacement(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	api := newTestAPI(t, server)
	policyID := seedNamed(t, fake, "Checkout", spiketest.PlatformTeamID)
	otherTeamPolicyID := seedNamed(t, fake, "Payments fallback", spiketest.PaymentsTeamID)
	archivedPolicyID := seedNamed(t, fake, "Retired fallback", spiketest.PlatformTeamID)
	fake.archiveOutOfBand(archivedPolicyID)

	reasons := map[string]string{
		otherTeamPolicyID: "Replacement escalation not found",
		archivedPolicyID:  "Replacement escalation is archived",
	}
	for replacementID, expectedReason := range reasons {
		err := api.archive(context.Background(), policyID, spiketest.PlatformTeamID, replacementID)
		var rejected *replacementRejectedError
		if !errors.As(err, &rejected) || rejected.Reason != expectedReason {
			t.Errorf("replacement %s: expected a replacementRejectedError saying %q, got %v",
				replacementID, expectedReason, err)
		}
	}
}

func TestOnlySpikesOwnNotFoundMeansGone(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	api := newTestAPI(t, server)
	ctx := context.Background()
	activeID := seedNamed(t, fake, "Checkout", spiketest.PlatformTeamID)
	archivedID := seedNamed(t, fake, "Retired", spiketest.PlatformTeamID)
	fake.archiveOutOfBand(archivedID)

	// Spike's own answers for an archived policy.
	if _, found, err := api.get(ctx, archivedID); found || err != nil {
		t.Errorf("GET's render404 must read as gone without an error, got found=%v err=%v", found, err)
	}
	if err := api.update(ctx, archivedID, oneSMSToBen()); !errors.Is(err, errPolicyArchived) {
		t.Errorf("update's 'No such escalation found' must be errPolicyArchived, got %v", err)
	}

	// A proxy's 404 page proves nothing about the policy, which is active.
	fake.answerNextRequestWithProxy404()
	if _, found, err := api.get(ctx, activeID); found || err == nil {
		t.Errorf("a proxy's 404 on GET must be an error, got found=%v err=%v", found, err)
	}
	fake.answerNextRequestWithProxy404()
	if err := api.update(ctx, activeID, oneSMSToBen()); err == nil || errors.Is(err, errPolicyArchived) {
		t.Errorf("a proxy's 404 on update must be a plain error, got %v", err)
	}
	fake.answerNextRequestWithProxy404()
	if err := api.archive(ctx, activeID, spiketest.PlatformTeamID, ""); err == nil || errors.Is(err, errPolicyNotInTeam) {
		t.Errorf("a proxy's 404 on archive must be a plain error, got %v", err)
	}
	if fake.stored(t, activeID).Archived {
		t.Fatal("the proxy was supposed to stop the archive from reaching Spike")
	}
}

func TestCreateSaysWhenThePolicyMayExist(t *testing.T) {
	server := spiketest.New(t)
	fake := newFakeEscalationAPI(t, server)
	api := newTestAPI(t, server)
	ctx := context.Background()

	var mayHaveSaved *createMayHaveSavedError

	// Spike validates before saving, so a 4xx proves nothing was saved.
	_, err := api.create(ctx, "", oneSMSToBen())
	if err == nil || errors.As(err, &mayHaveSaved) {
		t.Errorf("a 400 must be a plain error, got %v", err)
	}

	fake.failCreateAfterSaving()
	_, err = api.create(ctx, spiketest.PlatformTeamID, oneSMSToBen())
	if !errors.As(err, &mayHaveSaved) {
		t.Errorf("a 500 after saving must be a createMayHaveSavedError, got %v", err)
	}
	if fake.policyCount() != 1 {
		t.Errorf("the fake should have saved the policy before failing, has %d", fake.policyCount())
	}
}

func TestMalformedPolicyIDsNeverLeaveTheProvider(t *testing.T) {
	server := spiketest.New(t)
	newFakeEscalationAPI(t, server)
	api := newTestAPI(t, server)
	ctx := context.Background()

	if _, _, err := api.get(ctx, "checkout"); err == nil {
		t.Error("get accepted a malformed id")
	}
	if err := api.update(ctx, "CHECKOUT", policyBody{}); err == nil {
		t.Error("update accepted a malformed id")
	}
	if err := api.archive(ctx, "64A000000000000000000011", spiketest.PlatformTeamID, ""); err == nil {
		t.Error("archive accepted a malformed id")
	}
	for _, request := range server.Requests() {
		if strings.HasPrefix(request.Path, "/escalations") {
			t.Errorf("a malformed id reached Spike, where it is a 500: %s %s", request.Method, request.Path)
		}
	}
}
