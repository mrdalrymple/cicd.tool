package web

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"app/internal/activity"
)

// Paths of the Activity page and its API, which belong to the status component.
const (
	ActivityPath    = "/activity"
	ActivityAPIPath = "/api/activity"
)

// ActivityReader reads the recorded events.
type ActivityReader interface {
	Activity(context.Context, activity.Query) (activity.Page, error)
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
		return page, err
	})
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
