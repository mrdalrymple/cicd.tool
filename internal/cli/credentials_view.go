package cli

import (
	"context"
	"slices"
	"sort"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/web"
)

// credentialPage gives the web UI a read-only view of the credentials: what
// the control repo declares in each store, whether each field has a value, and
// the audit trail. It reads no value into anything it returns.
type credentialPage struct {
	workspace string
	settings  credentialDefiner
	store     *localdata.Store
	lookup    config.LookupEnv
}

func newCredentialPage(workspace string, settings credentialDefiner, store *localdata.Store, lookup config.LookupEnv) credentialPage {
	return credentialPage{workspace: workspace, settings: settings, store: store, lookup: lookup}
}

func (p credentialPage) CredentialInfo(ctx context.Context) ([]web.CredentialInfo, error) {
	cfg, err := credentialConfig(p.settings)
	if err != nil {
		return nil, err
	}
	used, err := p.store.CredentialLastUsed(ctx)
	if err != nil {
		return nil, err
	}
	env := credentials.Environment{Lookup: p.lookup}
	result := []web.CredentialInfo{}
	for _, def := range cfg.Stores {
		var set []string
		var setErr error
		if def.Type == credentials.StoreBuiltin {
			set, setErr = builtinStore(p.workspace, def, p.lookup).Refs()
		}
		ids := make([]string, 0, len(def.Credentials))
		for id := range def.Credentials {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			cred, _ := def.Declared(id)
			info := web.CredentialInfo{Store: def.Name, StoreType: def.Type, Use: string(def.Use), Name: id, Type: string(cred.Type)}
			if at, ok := used[def.Name+"/"+id]; ok {
				info.LastUsed = &at
			}
			fields, _ := cred.Type.Fields()
			for _, field := range fields {
				ref := def.RefFor(cred, field)
				state, detail := web.CredentialUnknown, ""
				switch def.Type {
				case credentials.StoreBuiltin:
					switch {
					case setErr != nil:
						detail = setErr.Error()
					case slices.Contains(set, ref):
						state = web.CredentialSet
					default:
						state = web.CredentialNotSet
					}
				case credentials.StoreEnv:
					if _, err := env.Resolve(ref); err != nil {
						state, detail = web.CredentialNotSet, err.Error()
					} else {
						state = web.CredentialSet
					}
				default:
					detail = "this store type is not checked from here"
				}
				info.Fields = append(info.Fields, web.CredentialField{
					Field: field, Reference: ref, Env: cred.EnvName(field), State: state, Detail: detail,
				})
			}
			result = append(result, info)
		}
	}
	return result, nil
}

func (p credentialPage) CredentialEvents(ctx context.Context, limit int) ([]web.CredentialEvent, error) {
	events, err := p.store.CredentialEvents(ctx, limit)
	if err != nil {
		return nil, err
	}
	result := make([]web.CredentialEvent, 0, len(events))
	for _, event := range events {
		result = append(result, web.CredentialEvent{
			OccurredAt: event.OccurredAt, Credential: event.Credential, Consumer: event.Consumer,
			Outcome: event.Outcome, Detail: event.Detail,
		})
	}
	return result, nil
}
