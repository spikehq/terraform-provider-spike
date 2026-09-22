// Package directory answers "who is this organisation, and which teams and
// users does it have?" for the API key the provider was configured with.
//
// Every resource validates the team and user ids it is given against this
// directory before sending them, so a typo'd or unrecognised id is caught with
// a clear error at plan time rather than producing a misattributed record. That
// makes the directory the provider's one owner of "is this id ours?".
package directory

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/spikehq/terraform-provider-spike/internal/client"
)

// Organization is the org that owns the API key.
type Organization struct {
	ID     string `json:"_id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Team is one team in the organisation. Only the fields the provider needs are
// decoded: the API also returns invite tokens, which must not be held.
type Team struct {
	ID          string   `json:"_id"`
	Name        string   `json:"name"`
	UID         string   `json:"uid"`
	Description string   `json:"desc"`
	Private     bool     `json:"private"`
	IsDefault   bool     `json:"defaultTeam"`
	MemberIDs   []string `json:"users"`
}

// User is one member of the organisation. Phone numbers, push tokens and the
// Slack sub-document are deliberately not decoded.
type User struct {
	ID        string   `json:"_id"`
	Email     string   `json:"email"`
	FirstName string   `json:"firstName"`
	LastName  string   `json:"lastName"`
	Role      string   `json:"role"`
	Timezone  string   `json:"timezone"`
	TeamIDs   []string `json:"teams"`
	Removed   bool     `json:"removed"`
}

// FullName joins the first and last name the way the Spike dashboard does.
func (user User) FullName() string {
	return strings.TrimSpace(user.FirstName + " " + user.LastName)
}

// Directory is loaded once per provider configuration.
type Directory struct {
	api          *client.Client
	organization Organization
	teams        []Team

	loadUsers sync.Once
	users     []User
	usersErr  error
}

// Load fetches the organisation and its teams. It is also the provider's
// credential check: a rejected API key fails here, before any plan is made.
func Load(ctx context.Context, api *client.Client) (*Directory, error) {
	var organization Organization
	if err := api.Do(ctx, client.Request{Method: http.MethodGet, Path: "/orgs/info"}, &organization); err != nil {
		return nil, fmt.Errorf("could not identify the organisation for this API key: %w", err)
	}
	if organization.ID == "" {
		return nil, fmt.Errorf("the Spike API did not return an organisation for this API key")
	}

	var teamsResponse struct {
		Teams []Team `json:"teams"`
	}
	if err := api.Do(ctx, client.Request{Method: http.MethodGet, Path: "/teams"}, &teamsResponse); err != nil {
		return nil, fmt.Errorf("could not list the organisation's teams: %w", err)
	}

	return &Directory{api: api, organization: organization, teams: teamsResponse.Teams}, nil
}

// NewForTesting builds a Directory without calling the API.
func NewForTesting(organization Organization, teams []Team, users []User) *Directory {
	directory := &Directory{organization: organization, teams: teams, users: users}
	directory.loadUsers.Do(func() {})
	return directory
}

// Organization returns the org that owns the API key.
func (d *Directory) Organization() Organization { return d.organization }

// Teams returns every team in the organisation, sorted by name.
func (d *Directory) Teams() []Team {
	teams := append([]Team(nil), d.teams...)
	sort.Slice(teams, func(i, j int) bool { return teams[i].Name < teams[j].Name })
	return teams
}

// Team finds a team by its _id.
func (d *Directory) Team(teamID string) (Team, bool) {
	for _, team := range d.teams {
		if team.ID == teamID {
			return team, true
		}
	}
	return Team{}, false
}

// HasTeam reports whether teamID is a team of this organisation. A team deleted
// in the dashboard disappears from here, which resources use to tell "my team
// is gone" apart from an API failure.
func (d *Directory) HasTeam(teamID string) bool {
	_, found := d.Team(teamID)
	return found
}

// RequireTeam returns an actionable error unless teamID belongs to this org.
func (d *Directory) RequireTeam(teamID string) error {
	if d.HasTeam(teamID) {
		return nil
	}
	return fmt.Errorf("team %q is not a team of the %q organisation. Teams this API key can use: %s",
		teamID, d.organization.Name, d.DescribeTeams())
}

// DefaultTeam picks the team to act for when the configuration names none:
// the only team, else the one flagged as the org default.
func (d *Directory) DefaultTeam() (Team, bool) {
	if len(d.teams) == 1 {
		return d.teams[0], true
	}
	for _, team := range d.teams {
		if team.IsDefault {
			return team, true
		}
	}
	return Team{}, false
}

// DescribeTeams lists teams as "Name (id)" for error messages.
func (d *Directory) DescribeTeams() string {
	teams := d.Teams()
	if len(teams) == 0 {
		return "none"
	}
	described := make([]string, 0, len(teams))
	for _, team := range teams {
		described = append(described, fmt.Sprintf("%s (%s)", team.Name, team.ID))
	}
	return strings.Join(described, ", ")
}

// Users returns every active (not removed) member of the organisation. The
// list is fetched on first use and cached for the rest of the run.
func (d *Directory) Users(ctx context.Context) ([]User, error) {
	d.loadUsers.Do(func() {
		var members []User
		err := d.api.Do(ctx, client.Request{Method: http.MethodGet, Path: "/orgs/members"}, &members)
		if err != nil {
			d.usersErr = fmt.Errorf("could not list the organisation's members: %w", err)
			return
		}
		for _, member := range members {
			if !member.Removed {
				d.users = append(d.users, member)
			}
		}
	})
	return d.users, d.usersErr
}

// User finds an active member by _id.
func (d *Directory) User(ctx context.Context, userID string) (User, bool, error) {
	users, err := d.Users(ctx)
	if err != nil {
		return User{}, false, err
	}
	for _, user := range users {
		if user.ID == userID {
			return user, true, nil
		}
	}
	return User{}, false, nil
}

// UserByEmail finds an active member by email, ignoring case: Spike stores
// emails lowercased at signup but compares them case-sensitively.
func (d *Directory) UserByEmail(ctx context.Context, email string) (User, bool, error) {
	users, err := d.Users(ctx)
	if err != nil {
		return User{}, false, err
	}
	for _, user := range users {
		if strings.EqualFold(user.Email, email) {
			return user, true, nil
		}
	}
	return User{}, false, nil
}

// RequireUser returns an actionable error unless userID is an active member.
func (d *Directory) RequireUser(ctx context.Context, userID string) error {
	_, found, err := d.User(ctx, userID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("user %q is not an active member of the %q organisation. Look users up with the spike_user data source",
			userID, d.organization.Name)
	}
	return nil
}
