package cli

import (
	"context"
	"slices"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/web"
)

// credentialPage gives the web UI a read-only view of the credentials: what
// the control repo defines, whether each field has a value, and the audit
// trail. It reads no value into anything it returns.
type credentialPage struct {
	settings credentialDefiner
	store    *localdata.Store
	builtin  *credentials.Store
	env      credentials.Environment
}

func newCredentialPage(workspace string, settings credentialDefiner, store *localdata.Store, lookup config.LookupEnv) credentialPage {
	return credentialPage{
		settings: settings, store: store,
		builtin: builtinStore(workspace, lookup),
		env:     credentials.Environment{Lookup: lookup},
	}
}

// definitions are the control repo's credentials plus the default webhook
// secret, exactly as the controller resolves them.
func (p credentialPage) definitions() ([]credentials.Definition, error) {
	return definitionsWithDefaults(p.settings)
}

func (p credentialPage) CredentialInfo(ctx context.Context) ([]web.CredentialInfo, error) {
	defs, err := p.definitions()
	if err != nil {
		return nil, err
	}
	set, setErr := p.builtin.Refs()
	used, err := p.store.CredentialLastUsed(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(defs, func(a, b credentials.Definition) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})
	result := make([]web.CredentialInfo, 0, len(defs))
	for _, def := range defs {
		info := web.CredentialInfo{
			Name: def.Name, Type: string(def.Type), Provider: def.Provider,
			Allowed: append([]string{}, def.Allowed...),
		}
		if at, ok := used[def.Name]; ok {
			info.LastUsed = &at
		}
		fields, _ := def.Type.Fields()
		for _, field := range fields {
			ref := def.Refs[field]
			if ref == "" && def.Provider == credentials.ProviderBuiltin {
				ref = def.Name + "/" + field
			}
			state, detail := web.CredentialUnknown, ""
			switch def.Provider {
			case credentials.ProviderBuiltin:
				if setErr != nil {
					detail = setErr.Error()
				} else if slices.Contains(set, ref) {
					state = web.CredentialSet
				} else {
					state = web.CredentialNotSet
				}
			case credentials.ProviderEnv:
				if _, err := p.env.Resolve(ref); err != nil {
					state, detail = web.CredentialNotSet, err.Error()
				} else {
					state = web.CredentialSet
				}
			default:
				detail = "this provider is not checked from here"
			}
			info.Fields = append(info.Fields, web.CredentialField{
				Field: field, Reference: ref, Env: def.EnvName(field), State: state, Detail: detail,
			})
		}
		result = append(result, info)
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
