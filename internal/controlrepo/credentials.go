package controlrepo

import (
	"fmt"
	"sort"

	"app/internal/credentials"
	"app/internal/imagename"
)

// InternalCredentials names the credentials the controller's own flows read.
// Each must be in an internal store, so a pipeline can never read one. Each is
// optional: without it the flow has no credential of its own (the webhook is
// then not served, and Git uses the host's configuration).
type InternalCredentials struct {
	WebhookSecret *credentials.Ref `yaml:"webhook_secret,omitempty"`
	GitRead       *credentials.Ref `yaml:"git_read,omitempty"`
}

// validateCredentialConfig names and checks the stores, and checks that every
// reference to one resolves to what the reference needs.
func validateCredentialConfig(registry *Registry) error {
	for name, store := range registry.CredentialStores {
		store.Name = name
		if err := store.Validate(); err != nil {
			return err
		}
		registry.CredentialStores[name] = store
	}
	// find checks that a reference reaches a declared credential of one type in
	// an internal store.
	find := func(what string, ref credentials.Ref, types ...credentials.Type) error {
		store, ok := registry.CredentialStores[ref.Store]
		if !ok {
			return fmt.Errorf("%s: credential store %q is not defined under credential_stores", what, ref.Store)
		}
		if store.Use != credentials.UseInternal {
			return fmt.Errorf("%s: credential store %q is for pipelines; the controller's own credentials must be in an internal store", what, ref.Store)
		}
		credential, ok := store.Declared(ref.Credential)
		if !ok {
			return fmt.Errorf("%s: credential store %q declares no credential %q", what, ref.Store, ref.Credential)
		}
		for _, want := range types {
			if credential.Type == want {
				return nil
			}
		}
		return fmt.Errorf("%s: %s is a %s credential, which this cannot use (want %v)", what, ref, credential.Type, types)
	}
	internal := registry.InternalCredentials
	for _, check := range []struct {
		what  string
		ref   *credentials.Ref
		types []credentials.Type
	}{
		{"internal_credentials.webhook_secret", internal.WebhookSecret, []credentials.Type{credentials.TypeToken}},
		{"internal_credentials.git_read", internal.GitRead, []credentials.Type{credentials.TypeToken, credentials.TypeBasic}},
	} {
		if check.ref == nil {
			continue
		}
		if err := find(check.what, *check.ref, check.types...); err != nil {
			return err
		}
	}
	if push := registry.Images.Push; push != nil {
		if _, err := imagename.RegistryHost(registry.Images.Prefix); err != nil {
			return fmt.Errorf("images.push: %w", err)
		}
		if (push.Store == "") != (push.Credential == "") {
			return fmt.Errorf("images.push: name both store and credential, or neither for a registry that needs no login")
		}
		if push.Store != "" {
			if err := find("images.push", credentials.Ref{Store: push.Store, Credential: push.Credential}, credentials.TypeBasic); err != nil {
				return err
			}
		}
	}
	signerCredential := func(what string, ref credentials.Ref) error {
		return find(what, ref, credentials.TypeToken, credentials.TypeBasic)
	}
	if err := registry.Signing.Validate(signerCredential); err != nil {
		return err
	}
	for _, registration := range registry.Repositories {
		if err := registry.Signing.ValidateRepository(registration.Signing, signerCredential); err != nil {
			return fmt.Errorf("repository %q: %w", registration.URL, err)
		}
		for _, name := range registration.CredentialStores {
			store, ok := registry.CredentialStores[name]
			if !ok {
				return fmt.Errorf("repository %q: credential store %q is not defined under credential_stores", registration.URL, name)
			}
			if store.Use != credentials.UsePipelines {
				return fmt.Errorf("repository %q: credential store %q is internal, which a repository cannot use; internal stores are for the controller", registration.URL, name)
			}
		}
	}
	return nil
}

// CredentialConfig returns the credential stores, sorted by name, and which
// stores each registered repository's pipelines may read.
func (r *Repository) CredentialConfig() (credentials.Config, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return credentials.Config{}, err
	}
	stores := make([]credentials.StoreDefinition, 0, len(registry.CredentialStores))
	for _, store := range registry.CredentialStores {
		stores = append(stores, store)
	}
	sort.Slice(stores, func(i, j int) bool { return stores[i].Name < stores[j].Name })
	granted := map[string][]string{}
	for _, registration := range registry.Repositories {
		key := normalizeRemote(registration.URL)
		for _, name := range registration.CredentialStores {
			if !contains(granted[key], name) {
				granted[key] = append(granted[key], name)
			}
		}
	}
	return credentials.Config{
		Stores:     stores,
		RepoStores: func(repoURL string) []string { return granted[normalizeRemote(repoURL)] },
	}, nil
}

// InternalCredentials returns the credentials the controller's own flows use.
func (r *Repository) InternalCredentials() (InternalCredentials, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return InternalCredentials{}, err
	}
	return registry.InternalCredentials, nil
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
