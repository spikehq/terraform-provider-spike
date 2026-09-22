package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spikehq/terraform-provider-spike/internal/client"
	"github.com/spikehq/terraform-provider-spike/internal/providerdata"
	"github.com/spikehq/terraform-provider-spike/internal/validators"
)

// This file is the only place that knows the /services routes and their wire
// shapes.

// notFoundMessage is how the service endpoints report "no such service". A 404
// without it is not evidence that a service is gone: it is the API's catch-all
// "no such route" answer, which means this provider built a path Spike does not
// have.
const notFoundMessage = "No such service found"

// searchPageSize is how many services one list request asks for. The list
// defaults to a small page, and it pages without a stable sort, so rows can
// shift between pages. One large page avoids both problems for any realistic
// team.
const searchPageSize = 1000

// maxSearchPages bounds paging in case a team really has more services than
// one page holds.
const maxSearchPages = 20

// serviceRecord is the part of a service document this provider reads.
//
// It is deliberately narrow. The read and list responses wrap each service in a
// large envelope that also carries unrelated organisation, member and incident
// fields. Decoding only the fields below keeps the rest out of provider memory
// beyond the raw response, and nothing here ever logs a body.
type serviceRecord struct {
	ID        string `json:"_id"`
	CounterID int64  `json:"counterId"`
	Name      string `json:"name"`
	// Description is absent when a service was created without one, and
	// null when a client sent null. Both read back as no description.
	Description *string  `json:"desc"`
	TeamIDs     []string `json:"teams"`
	// Archived is Spike's soft delete. Reads still return archived services,
	// so the provider treats an archived service as gone itself.
	Archived  bool   `json:"archive"`
	CreatedAt string `json:"createdAt"`
}

// serviceWriteBody is the complete body of a create or an update.
//
// Nothing else is sent. The create stores whatever fields the body carries, so
// the provider sends only name and desc and never a field such as `teams`,
// `_id` or `archive`. The update replaces the service's teams when the body
// names `teams`, and it assigns `desc` every time, so leaving it out would
// erase the description: it is always sent, as "" when there is none.
type serviceWriteBody struct {
	Name        string `json:"name"`
	Description string `json:"desc"`
}

// servicesAPI makes the /services calls for one provider configuration.
type servicesAPI struct {
	client *client.Client
}

// create adds a service to a team: POST /services/create with x-team-id. The
// response is the saved document at the top level, not an envelope.
//
// Spike answers 2xx only after saving, so a 2xx answer this provider cannot
// read is not a failed create: it is reported as an unreadableCreateAnswerError,
// which says the service exists.
func (api servicesAPI) create(ctx context.Context, teamID string, body serviceWriteBody) (serviceRecord, error) {
	var created serviceRecord
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodPost,
		Path:   "/services/create",
		TeamID: teamID,
		Body:   body,
	}, &created)
	if isUndecodableAnswer(err) {
		return serviceRecord{}, &unreadableCreateAnswerError{problem: err.Error()}
	}
	if err != nil {
		return serviceRecord{}, err
	}
	if created.ID == "" {
		return serviceRecord{}, &unreadableCreateAnswerError{
			problem: "POST /services/create: the answer did not include the new service's id",
		}
	}
	return created, nil
}

// read fetches a service by its _id: GET /services/{_id}?perPage=1.
//
// The lookup finds the service by its id from any team, but the request still
// needs an x-team-id that names a team which currently exists, so lookupTeamID
// must be a team that exists right now; see teamForReadByID.
//
// The same route also accepts a counterId, and it reads any value that is not
// an ObjectId as one ("7", or "7abc" as 7, naming service 7 of the x-team-id
// team), so only a canonical _id is sent here, just as counterRoute only ever
// builds canonical counterId paths.
func (api servicesAPI) read(ctx context.Context, serviceID, lookupTeamID string) (serviceRecord, error) {
	if !validators.IsObjectID(serviceID) {
		return serviceRecord{}, fmt.Errorf("%q is not a service id (24 lowercase hexadecimal characters), "+
			"so Terraform did not look it up: Spike would read it as the counter_id of some other service", serviceID)
	}
	return api.readOne(ctx, "/services/"+serviceID, lookupTeamID)
}

// readByCounter fetches the service that counterID names within a team:
// GET /services/{counterId}?perPage=1 with x-team-id. It resolves the counterId
// the same way update and archive do, so it shows which service those writes
// would hit.
func (api servicesAPI) readByCounter(ctx context.Context, teamID string, counterID int64) (serviceRecord, error) {
	path, err := counterRoute(counterID, "")
	if err != nil {
		return serviceRecord{}, err
	}
	return api.readOne(ctx, path, teamID)
}

// readOne decodes only `.service` from the read envelope. perPage=1 keeps the
// embedded incident page small: it defaults to a large page, and perPage=0
// would be unbounded.
func (api servicesAPI) readOne(ctx context.Context, path, teamID string) (serviceRecord, error) {
	var envelope struct {
		Service *serviceRecord `json:"service"`
	}
	err := api.client.Do(ctx, client.Request{
		Method: http.MethodGet,
		Path:   path,
		Query:  url.Values{"perPage": {"1"}},
		TeamID: teamID,
	}, &envelope)
	if err != nil {
		return serviceRecord{}, err
	}
	if envelope.Service == nil || envelope.Service.ID == "" {
		return serviceRecord{}, fmt.Errorf("GET %s: the response did not include the service", path)
	}
	return *envelope.Service, nil
}

// update renames or re-describes a service: PUT /services/{counterId}/update
// with x-team-id set to the team the counterId belongs to. The route addresses
// the service by counterId alone.
func (api servicesAPI) update(ctx context.Context, teamID string, counterID int64, body serviceWriteBody) error {
	path, err := counterRoute(counterID, "update")
	if err != nil {
		return err
	}
	return api.client.Do(ctx, client.Request{
		Method: http.MethodPut,
		Path:   path,
		TeamID: teamID,
		Body:   body,
	}, nil)
}

// archive soft-deletes a service: DELETE /services/{counterId}/archive with
// x-team-id. Despite the route naming its path parameter `id`, it addresses the
// service by counterId, so it must only ever see a counterId. Archiving an
// already archived service answers 200 again, which makes repeats harmless.
func (api servicesAPI) archive(ctx context.Context, teamID string, counterID int64) error {
	path, err := counterRoute(counterID, "archive")
	if err != nil {
		return err
	}
	return api.client.Do(ctx, client.Request{
		Method: http.MethodDelete,
		Path:   path,
		TeamID: teamID,
	}, nil)
}

// listTeam lists every live service of a team: GET /services with no q.
// Callers filter the result, e.g. by counterId, which the list cannot do.
func (api servicesAPI) listTeam(ctx context.Context, teamID string) ([]serviceRecord, error) {
	return api.search(ctx, teamID, "")
}

// search lists a team's live services whose name or description contains
// text, ignoring case: GET /services?q=…. Callers filter the result for exact
// matches. An empty text sends no q, which lists them all.
//
// teamID is required: without a valid team the list is not scoped to one team,
// so callers validate the team before searching.
func (api servicesAPI) search(ctx context.Context, teamID, text string) ([]serviceRecord, error) {
	if teamID == "" {
		return nil, errors.New("searching services needs a team: without one Spike searches the whole organisation")
	}

	var found []serviceRecord
	seen := map[string]bool{}
	for page := 1; page <= maxSearchPages; page++ {
		query := url.Values{
			"perPage": {strconv.Itoa(searchPageSize)},
			"page":    {strconv.Itoa(page)},
		}
		if text != "" {
			query.Set("q", text)
		}

		var response struct {
			TotalServices int             `json:"totalServices"`
			Services      []serviceRecord `json:"services"`
		}
		err := api.client.Do(ctx, client.Request{
			Method: http.MethodGet,
			Path:   "/services",
			Query:  query,
			TeamID: teamID,
		}, &response)
		if err != nil {
			return nil, err
		}

		for _, service := range response.Services {
			if !seen[service.ID] {
				seen[service.ID] = true
				found = append(found, service)
			}
		}

		lastPage := len(response.Services) < searchPageSize || page*searchPageSize >= response.TotalServices
		if lastPage {
			break
		}
	}
	return found, nil
}

// counterRoute builds /services/{counterId} and /services/{counterId}/{action}.
//
// The three routes that take a counterId parse it differently, so a value that
// is not a canonical decimal can name different services on different routes:
// "1e1" may read service 1 but update service 10, and an _id such as "6af1…"
// may archive service 6. Only the canonical decimal form of a positive integer
// names the same service on all three routes, which is the only form this
// function produces. A zero counter (e.g. a null counter_id in state) is
// refused rather than turned into "/services/0/archive".
func counterRoute(counterID int64, action string) (string, error) {
	if counterID <= 0 {
		return "", fmt.Errorf("the service's counter_id is %d, which cannot address a Spike service. "+
			"Run `terraform apply -refresh-only` to read it again", counterID)
	}
	route := "/services/" + strconv.FormatInt(counterID, 10)
	if action != "" {
		route += "/" + action
	}
	return route, nil
}

// isServiceNotFound reports the endpoints' own "No such service found" 404,
// which covers a service that never existed, is not visible to this
// organisation, or (for the counterId routes) is not in the x-team-id team.
func isServiceNotFound(err error) bool {
	apiError, ok := client.AsAPIError(err)
	return ok && client.IsNotFound(err) && apiError.Message == notFoundMessage
}

// createOutcome is what a failed create says about the service it tried to
// make. Creates are never retried (create is not idempotent), so when a service
// may exist the error has to say so and point at `terraform import`.
type createOutcome int

const (
	// createNotSaved: Spike refused the request before saving anything. Spike
	// validates first, so every 4xx lands here, as does a request that never
	// left this provider.
	createNotSaved createOutcome = iota
	// createFinishedMaybeSaved: Spike itself failed (5xx) after the point where
	// it may already have saved the service, so the service may exist, but the
	// request has finished: a search now shows whether it does.
	createFinishedMaybeSaved
	// createMayStillBeSaving: no answer came back. The connection was lost or
	// timed out, or a gateway answered for it (502, 503, 504). Spike may still
	// be running, so a service can appear after a search found none.
	createMayStillBeSaving
	// createSavedUnreadably: Spike answered 2xx, which it does only after
	// saving, but the answer did not say which service it saved.
	createSavedUnreadably
)

// classifyCreateFailure decides what a failed create left behind.
func classifyCreateFailure(err error) createOutcome {
	var unreadableAnswer *unreadableCreateAnswerError
	if errors.As(err, &unreadableAnswer) {
		return createSavedUnreadably
	}
	var transportError *client.TransportError
	if errors.As(err, &transportError) {
		return createMayStillBeSaving
	}
	switch status := client.StatusCode(err); {
	case status == http.StatusBadGateway, status == http.StatusServiceUnavailable, status == http.StatusGatewayTimeout:
		return createMayStillBeSaving
	case status >= http.StatusInternalServerError:
		return createFinishedMaybeSaved
	}
	return createNotSaved
}

// unreadableCreateAnswerError is a 2xx answer to a create that this provider
// could not read. Spike saved the service, but Terraform does not know its id.
type unreadableCreateAnswerError struct {
	problem string
}

func (e *unreadableCreateAnswerError) Error() string { return e.problem }

// isUndecodableAnswer reports the error client.Do returns when an answer's
// body is not the JSON expected. client.Do decodes only 2xx answers, so such
// an error means Spike accepted the request.
func isUndecodableAnswer(err error) bool {
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	return errors.As(err, &syntaxError) || errors.As(err, &typeError)
}

// teamForReadByID picks the x-team-id for a read by _id. The read finds the
// service without the team, but the request still needs a team that currently
// exists, so a team that has been deleted fails. Deleting a team archives or
// detaches its services and then removes the team, so a team id kept in state
// can outlive its team.
//
// The candidates are tried in order, then the provider's default team, then
// any team of the organisation.
func teamForReadByID(provider *providerdata.Data, candidateTeamIDs ...string) (string, error) {
	candidates := make([]string, 0, len(candidateTeamIDs)+1)
	candidates = append(candidates, candidateTeamIDs...)
	candidates = append(candidates, provider.DefaultTeamID)
	for _, teamID := range candidates {
		if teamID != "" && provider.Directory.HasTeam(teamID) {
			return teamID, nil
		}
	}
	if teams := provider.Directory.Teams(); len(teams) > 0 {
		return teams[0].ID, nil
	}
	return "", fmt.Errorf("the %q organisation has no teams, and Spike cannot read a service without one",
		provider.Directory.Organization().Name)
}
