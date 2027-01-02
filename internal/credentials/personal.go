package credentials

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"app/internal/product"
)

// Personal resolves the credentials of builds that have no control repo. A
// credential is one value or a login, whichever its user gave. It comes from the
// environment, under a name that follows from its address, or from the values
// that were saved for one repository.
type Personal struct {
	Lookup func(string) (string, bool)
	// Saved holds the values of one repository only. Nil has none.
	Saved    *Store
	Recorder Recorder
}

// PersonalVariable is the environment variable that holds a token. Those of a
// login have _USERNAME and _PASSWORD after it.
func PersonalVariable(name string) (string, error) {
	ref, err := ParseRef(name)
	if err != nil {
		return "", err
	}
	return product.EnvCredentialNamespace + envSafe(ref.Store) + "_" + envSafe(ref.Credential), nil
}

// savedRef is the key of a field in the store.
func savedRef(name, field string) string { return name + "/" + field }

// Find says what a credential is, and whether any of it comes from the
// environment. The error is ErrNotSet when there is no such credential, or only
// half of a login.
func (p Personal) Find(name string) (kind Type, fromEnvironment bool, err error) {
	variable, err := PersonalVariable(name)
	if err != nil {
		return "", false, err
	}
	inEnvironment := func(field string) bool {
		_, err := Environment{Lookup: p.Lookup}.Resolve(fieldVariable(variable, field))
		return err == nil
	}
	var saved []string
	if p.Saved != nil {
		if saved, err = p.Saved.Refs(); err != nil {
			return "", false, err
		}
	}
	isSaved := func(field string) bool { return slices.Contains(saved, savedRef(name, field)) }
	if inEnvironment(FieldToken) {
		return TypeToken, true, nil
	}
	fromEnvironment = inEnvironment(FieldUsername) || inEnvironment(FieldPassword)
	if !fromEnvironment && isSaved(FieldToken) {
		return TypeToken, false, nil
	}
	if !fromEnvironment && !isSaved(FieldUsername) {
		return "", false, fmt.Errorf("credential %s: %w", name, ErrNotSet)
	}
	for _, field := range []string{FieldUsername, FieldPassword} {
		if !inEnvironment(field) && !isSaved(field) {
			return "", fromEnvironment, fmt.Errorf("credential %s has no %s, only the other half of its login: %w", name, field, ErrNotSet)
		}
	}
	return TypeBasic, fromEnvironment, nil
}

func fieldVariable(variable, field string) string {
	if field == FieldToken {
		return variable
	}
	return variable + "_" + strings.ToUpper(field)
}

// Save keeps a credential in place of what was saved under its name.
func (p Personal) Save(name string, kind Type, values map[string]string) error {
	if _, err := ParseRef(name); err != nil {
		return err
	}
	fields, err := kind.Fields()
	if err != nil {
		return err
	}
	for _, field := range fields {
		if err := p.Saved.Set(savedRef(name, field), values[field]); err != nil {
			return fmt.Errorf("save credential %s: %w", name, err)
		}
	}
	for _, field := range []string{FieldToken, FieldUsername, FieldPassword} {
		if slices.Contains(fields, field) {
			continue
		}
		if err := p.Saved.Delete(savedRef(name, field)); err != nil && !errors.Is(err, ErrNotSet) {
			return fmt.Errorf("replace credential %s: %w", name, err)
		}
	}
	return nil
}

// StageEnv returns the environment variables that a stage gets for the
// credentials it asks for, all or none.
func (p Personal) StageEnv(consumer Consumer, names []string) (map[string]string, error) {
	// The same rules as for a server, over stores that hold just these.
	stores := map[string]StoreDefinition{}
	from := map[string]string{} // saved values by the variable that would win
	for _, name := range names {
		kind, _, err := p.Find(name)
		if err != nil {
			if p.Recorder != nil {
				p.Recorder.Record(Event{Time: time.Now(), Credential: name, Consumer: consumer, Outcome: OutcomeFailed, Detail: "unresolved"})
			}
			return nil, err
		}
		ref, _ := ParseRef(name) // Find has checked it
		store, known := stores[ref.Store]
		if !known {
			store = StoreDefinition{Name: ref.Store, Type: StoreEnv, Use: UsePipelines, Prefix: envSafe(ref.Store) + "_",
				Credentials: map[string]Credential{}}
		}
		credential := Credential{ID: ref.Credential, Type: kind}
		store.Credentials[ref.Credential] = credential
		stores[ref.Store] = store
		fields, _ := kind.Fields()
		for _, field := range fields {
			from[store.RefFor(credential, field)] = savedRef(name, field)
		}
	}
	var config Config
	for _, store := range stores {
		config.Stores = append(config.Stores, store)
	}
	config.RepoStores = func(string) []string {
		var granted []string
		for name := range stores {
			granted = append(granted, name)
		}
		return granted
	}
	provider := personalProvider{environment: Environment{Lookup: p.Lookup}, saved: p.Saved, refs: from}
	resolver, err := NewResolver(config, func(StoreDefinition) (SecretProvider, error) { return provider, nil }, p.Recorder)
	if err != nil {
		return nil, err
	}
	return resolver.StageEnv(consumer, names)
}

type personalProvider struct {
	environment Environment
	saved       *Store
	refs        map[string]string
}

func (p personalProvider) Resolve(variable string) (string, error) {
	value, err := p.environment.Resolve(variable)
	if err == nil || p.saved == nil || !errors.Is(err, ErrNotSet) {
		return value, err
	}
	return p.saved.Resolve(p.refs[variable])
}
