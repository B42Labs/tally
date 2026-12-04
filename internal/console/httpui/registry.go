package httpui

import (
	"context"
	"fmt"

	"github.com/b42labs/tally/internal/console/reporting"
	"github.com/b42labs/tally/internal/reporting/httpapi"
)

// projectPageLimit is how many projects one registry call asks for, the most
// the API serves in one page.
const projectPageLimit = 1000

// projectKey is the pair a resource names its project by.
type projectKey struct{ Cloud, ExternalID string }

// registry is the part of the project registry a page read, keyed by the pair
// each project carries.
type registry map[projectKey]httpapi.Project

// readRegistry reads every registered project the query admits, following the
// cursor to the end of the list. Each call is recorded on the page, and each
// project is keyed by its own pair rather than by what the query asked for, so
// a project of another pair never stands in.
//
// The client refuses a page that repeats the cursor it was given; a longer
// cycle is refused here, by the cursors already followed.
func (h *handlers) readRegistry(ctx context.Context, q reporting.ProjectsQuery, src *sources) (registry, error) {
	q.Limit = projectPageLimit
	q.Cursor = ""

	reg := registry{}
	followed := map[string]bool{}
	for {
		page, request, err := h.api.ListProjects(ctx, q)
		src.api(request)
		if err != nil {
			return nil, apiFailed(err)
		}
		for _, project := range page.Items {
			reg[projectKey{Cloud: project.Cloud, ExternalID: project.ExternalId}] = project
		}

		if page.NextCursor == nil {
			return reg, nil
		}
		cursor := *page.NextCursor
		if followed[cursor] {
			return nil, apiFailed(fmt.Errorf("the project list named the cursor %q a second time, which would never end", cursor))
		}
		followed[cursor] = true
		q.Cursor = cursor
	}
}

// projectRef is a project as a resource page prints it: the external id, the
// registered name, and where the link leads. A project the registry does not
// hold leads to its resources, because it has no project page.
type projectRef struct {
	ID         string
	Name       string
	Link       string
	Registered bool
}

// ref is the project a resource names, looked up in what the page read. A
// resource that names no project gets the zero value, which prints nothing.
func (reg registry) ref(cloud, externalID string) projectRef {
	if externalID == "" {
		return projectRef{}
	}
	project, registered := reg[projectKey{Cloud: cloud, ExternalID: externalID}]
	if !registered {
		return projectRef{
			ID:   externalID,
			Link: link("/resources", "cloud", cloud, "project_id", externalID, statusParameter, "all"),
		}
	}
	return projectRef{
		ID:         externalID,
		Name:       optString(project.Name, ""),
		Link:       projectLink(cloud, externalID),
		Registered: true,
	}
}

// text is what a project column sorts and filters on: the name and the id of
// a named project, the id of one without a name, and the id with the words
// the page marks an unregistered one with.
func (p projectRef) text() string {
	switch {
	case p.ID == "":
		return ""
	case !p.Registered:
		return p.ID + " not registered"
	case p.Name != "":
		return p.Name + " " + p.ID
	default:
		return p.ID
	}
}
