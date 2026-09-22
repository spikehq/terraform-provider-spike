package service

import (
	"context"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// IsArchivedOrGone reports whether Spike says a service is archived or does
// not exist, reading it exactly as the resource does (servicesAPI.read and
// isServiceNotFound), so the live acceptance test's CheckDestroy in package
// service_test cannot drift from api.go. lookupTeamID must be a team that
// exists (see teamForReadByID).
func IsArchivedOrGone(ctx context.Context, api *client.Client, lookupTeamID, serviceID string) (bool, error) {
	service, err := servicesAPI{client: api}.read(ctx, serviceID, lookupTeamID)
	if isServiceNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return service.Archived, nil
}
