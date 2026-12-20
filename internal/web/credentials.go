package web

import (
	"context"
	"net/http"
	"time"
)

// Credential field states. The page can say whether a value exists, never what
// it is; values are written only through the command line.
const (
	CredentialSet     = "set"
	CredentialNotSet  = "not set"
	CredentialUnknown = "unknown"
)

// CredentialField is one field of a credential and where it comes from.
type CredentialField struct {
	Field string `json:"field"`
	// Reference is the provider reference, never a value.
	Reference string `json:"reference"`
	// Env is the variable a stage that asks for the credential receives.
	Env    string `json:"env"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// CredentialInfo is a credential as the control repo declares it, with the
// store that holds it.
type CredentialInfo struct {
	// Store is the store's name; StoreType is builtin or env; Use is internal
	// (the controller's own flows) or pipelines.
	Store     string `json:"store"`
	StoreType string `json:"store_type"`
	Use       string `json:"use"`
	// Name is the credential's id within the store.
	Name     string            `json:"name"`
	Type     string            `json:"type"`
	Fields   []CredentialField `json:"fields"`
	LastUsed *time.Time        `json:"last_used,omitempty"`
}

// CredentialEvent is a recorded use or change of a credential.
type CredentialEvent struct {
	OccurredAt time.Time `json:"occurred_at"`
	Credential string    `json:"credential"`
	Consumer   string    `json:"consumer"`
	Outcome    string    `json:"outcome"`
	Detail     string    `json:"detail,omitempty"`
}

// Credentials reads credential definitions and their audit trail. It must not
// expose a value.
type Credentials interface {
	CredentialInfo(context.Context) ([]CredentialInfo, error)
	CredentialEvents(ctx context.Context, limit int) ([]CredentialEvent, error)
}

// recentCredentialEvents bounds the audit list the page shows.
const recentCredentialEvents = 50

func credentialsElsewhere(writer http.ResponseWriter) {
	http.Error(writer, "credential pages are not served here: this server has no credential access",
		http.StatusNotFound)
}

func (h Handler) credentialsAPI(writer http.ResponseWriter, request *http.Request) {
	if h.Credentials == nil {
		credentialsElsewhere(writer)
		return
	}
	h.writeShared(writer, request, func(ctx context.Context) (any, error) {
		credentials, err := h.Credentials.CredentialInfo(ctx)
		if err != nil {
			return nil, err
		}
		events, err := h.Credentials.CredentialEvents(ctx, recentCredentialEvents)
		if err != nil {
			return nil, err
		}
		if credentials == nil {
			credentials = []CredentialInfo{}
		}
		if events == nil {
			events = []CredentialEvent{}
		}
		return struct {
			Credentials []CredentialInfo  `json:"credentials"`
			Events      []CredentialEvent `json:"events"`
		}{credentials, events}, nil
	})
}
