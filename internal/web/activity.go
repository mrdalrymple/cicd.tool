package web

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"app/internal/activity"
	"app/internal/sourcelink"
)

// Paths of the Activity page and its API, which belong to the status component.
const (
	ActivityPath    = "/activity"
	ActivityAPIPath = "/api/activity"
)

// ActivityReader reads the recorded events.
type ActivityReader interface {
	Activity(context.Context, activity.Query) (activity.Page, error)
	Running(ctx context.Context, now time.Time) (activity.Now, error)
}

// ActivityLinks finds the pages on the hosting services that events link to.
type ActivityLinks interface {
	SourceLinks
	// DiffURL returns the page with the changes between two commits, or "".
	DiffURL(repositoryURL, from, to string) (string, error)
	// DefinitionURL returns the page that shows how the control repo defines a
	// repository, or "".
	DefinitionURL(ctx context.Context, repositoryURL string) (string, error)
}

// activityAnswer is the API's answer: a page of events with their links.
type activityAnswer struct {
	activity.Page
	Events []linkedEvent `json:"events"`
	// Now is left out of an answer to Before.
	Now *linkedNow `json:"now,omitempty"`
	// LinkError says why links are missing.
	LinkError string `json:"link_error,omitempty"`
}

type linkedNow struct {
	activity.Now
	Running []linkedEvent `json:"running"`
}

type linkedEvent struct {
	activity.Event
	CommitURL     string `json:"commit_url,omitempty"`
	DiffURL       string `json:"diff_url,omitempty"`
	DefinitionURL string `json:"definition_url,omitempty"`
}

const (
	defaultActivityLimit = 500
	maxActivityLimit     = 1000
)

func (h StatusHandler) serveActivityPage(writer http.ResponseWriter) {
	// Like the Status page, it uses no shared assets: with a token set, a
	// browser could load the page but not those.
	page := strings.Replace(activityPage, "__LINKED__", strconv.FormatBool(h.ShowNavigation), 1)
	writePage(writer, page, "activity", h.tabs())
}

func (h StatusHandler) activity(writer http.ResponseWriter, request *http.Request) {
	if h.Activity == nil {
		h.proxy(writer, request, ActivityAPIPath)
		return
	}
	query, err := activityQuery(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	h.Cache.serve(writer, request, func(ctx context.Context) (any, error) {
		page, err := h.Activity.Activity(ctx, query)
		if err != nil {
			return nil, err
		}
		answer := activityAnswer{Page: page}
		answer.Events, err = h.link(ctx, page.Events)
		if err != nil {
			answer.LinkError = err.Error()
		}
		if query.Before > 0 {
			return answer, nil
		}
		now, err := h.Activity.Running(ctx, time.Now())
		if err != nil {
			return nil, err
		}
		answer.Now = &linkedNow{Now: now}
		answer.Now.Running, err = h.link(ctx, now.Running)
		if err != nil {
			answer.LinkError = err.Error()
		}
		return answer, nil
	})
}

func (h StatusHandler) diffURL(repositoryURL, from, to string) (string, error) {
	if h.Links == nil {
		return sourcelink.DiffURL(nil, repositoryURL, from, to), nil
	}
	return h.Links.DiffURL(repositoryURL, from, to)
}

// link adds the links to events. An error only means that links are missing.
func (h StatusHandler) link(ctx context.Context, events []activity.Event) ([]linkedEvent, error) {
	linked := make([]linkedEvent, len(events))
	var problem error
	commits, definitions := map[[2]string]string{}, map[string]string{}
	for index, event := range events {
		linked[index].Event = event
		if event.Repository == "" {
			continue
		}
		definition, known := definitions[event.Repository]
		if !known && h.Links != nil {
			var err error
			if definition, err = h.Links.DefinitionURL(ctx, event.Repository); err != nil {
				problem = err
			}
			definitions[event.Repository] = definition
		}
		linked[index].DefinitionURL = definition
		if event.Commit == "" {
			continue
		}
		key := [2]string{event.Repository, event.Commit}
		commit, known := commits[key]
		if !known {
			if h.Links == nil {
				commit = sourcelink.CommitURL(nil, event.Repository, event.Commit)
			} else {
				var err error
				if commit, err = h.Links.CommitURL(event.Repository, event.Commit); err != nil {
					problem = err
				}
			}
			commits[key] = commit
		}
		linked[index].CommitURL = commit
		if event.Previous != "" {
			var err error
			if linked[index].DiffURL, err = h.diffURL(event.Repository, event.Previous, event.Commit); err != nil {
				problem = err
			}
		}
	}
	return linked, problem
}

func activityQuery(request *http.Request) (activity.Query, error) {
	values := request.URL.Query()
	query := activity.Query{
		Component: values.Get("component"), Instance: values.Get("instance"),
		Repository: values.Get("repository"), Problems: values.Get("problems") == "1",
	}
	for name, into := range map[string]*int64{"after": &query.After, "before": &query.Before} {
		if text := values.Get(name); text != "" {
			id, err := strconv.ParseInt(text, 10, 64)
			if err != nil || id < 1 {
				return activity.Query{}, httpError{http.StatusBadRequest, name + " must be the ID of an event"}
			}
			*into = id
		}
	}
	if query.After > 0 && query.Before > 0 {
		return activity.Query{}, httpError{http.StatusBadRequest, "after and before cannot be combined"}
	}
	query.Limit = defaultActivityLimit
	if text := values.Get("limit"); text != "" {
		limit, err := strconv.Atoi(text)
		if err != nil || limit < 1 || limit > maxActivityLimit {
			return activity.Query{}, httpError{http.StatusBadRequest, "limit must be between 1 and " + strconv.Itoa(maxActivityLimit)}
		}
		query.Limit = limit
	}
	return query, nil
}
