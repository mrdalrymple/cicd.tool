package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/product"
	"app/internal/source"
)

// The control repo's internal_credentials block names the credentials the
// controller's own flows use, each in an internal store: the webhook secret, and
// the Git read login. The registry login is named under images.push. There are
// no defaults and no environment variables: a flow whose credential is not named
// has none (the webhook listener is not served; Git uses the host's own
// configuration).
const webhookRole = "webhook"

// credentialDefiner is what a control repo gives credential resolution.
type credentialDefiner interface {
	CredentialConfig() (credentials.Config, error)
	InternalCredentials() (controlrepo.InternalCredentials, error)
}

// credentialConfig is the control repo's stores; settings may be nil.
func credentialConfig(settings credentialDefiner) (credentials.Config, error) {
	if settings == nil {
		return credentials.Config{}, nil
	}
	return settings.CredentialConfig()
}

// builtinStore opens the built-in store a definition describes. A store with
// its own key uses only that key; the others share the workspace's master key.
func builtinStore(workspace string, def credentials.StoreDefinition, lookup config.LookupEnv) *credentials.Store {
	src := credentials.KeySource{EnvKey: product.EnvMasterKey, EnvKeyFile: product.EnvMasterKeyFile, Lookup: lookup}
	if def.Key != nil {
		src = credentials.KeySource{EnvKey: def.Key.Env, KeyFile: def.Key.File, Strict: true, Lookup: lookup}
	}
	return credentials.OpenStore(workspace, def.Name, src)
}

// providerFor builds the reader for a store.
func providerFor(workspace string, lookup config.LookupEnv) credentials.ProviderFor {
	return func(def credentials.StoreDefinition) (credentials.SecretProvider, error) {
		switch def.Type {
		case credentials.StoreBuiltin:
			return builtinStore(workspace, def, lookup), nil
		case credentials.StoreEnv:
			return credentials.Environment{Lookup: lookup}, nil
		}
		return nil, fmt.Errorf("unknown credential store type %q", def.Type)
	}
}

// liveCredentials builds the resolver the controller uses. settings may be
// nil when no control repo is open.
func liveCredentials(workspace string, settings credentialDefiner, lookup config.LookupEnv, recorder credentials.Recorder) credentials.Live {
	return credentials.Live{
		Recorder: recorder,
		Provider: providerFor(workspace, lookup),
		Config:   func() (credentials.Config, error) { return credentialConfig(settings) },
	}
}

// webhookSecret resolves the webhook secret for the controller from the
// credential internal_credentials.webhook_secret names.
func webhookSecret(live credentials.Live, settings credentialDefiner) (string, error) {
	if settings == nil {
		return "", fmt.Errorf("no control repo is configured, so there is no internal_credentials.webhook_secret to read")
	}
	internal, err := settings.InternalCredentials()
	if err != nil {
		return "", err
	}
	if internal.WebhookSecret == nil {
		return "", fmt.Errorf("the control repo does not set internal_credentials.webhook_secret")
	}
	values, err := live.Internal(webhookRole, *internal.WebhookSecret, credentials.TypeToken)
	if err != nil {
		return "", err
	}
	return values[credentials.FieldToken], nil
}

// auditRecorder stores credential events in the database. It returns nil when
// there is no database, and reports a failed write instead of dropping it.
func auditRecorder(store *localdata.Store, out io.Writer) credentials.Recorder {
	if store == nil {
		return nil
	}
	return localdata.CredentialRecorder{Store: store, OnError: func(err error) {
		fmt.Fprintf(out, "[credentials] Warning: audit event was not recorded: %v\n", err)
	}}
}

// pruneCredentialAudit applies the configured audit retention.
func pruneCredentialAudit(ctx context.Context, store *localdata.Store, cfg config.Config, out io.Writer) error {
	r := cfg.CredentialAudit.Retention()
	pruned, err := store.PruneCredentialAudit(ctx, time.Now(), localdata.AuditRetention{
		ChangeDays: r.ChangeDays, ResolveDays: r.ResolveDays, MaxResolveRows: r.MaxResolveRows,
	})
	if err != nil {
		return err
	}
	if pruned.Changes+pruned.Resolves+pruned.UsageRollups > 0 {
		fmt.Fprintf(out, "Credential audit pruned: %d change events, %d resolves rolled up, %d old rollups.\n",
			pruned.Changes, pruned.Resolves, pruned.UsageRollups)
	}
	return nil
}

// The Git read credential is internal_credentials.git_read: a token or basic
// credential in an internal store, used for the controller's clone and fetch of
// repositories over HTTP(S). When the control repo does not set it, Git is left
// to the host's own configuration, as before; that is the documented behavior,
// not a fallback for a failed lookup.
const (
	gitReadRole = "git-read"
	// gitTokenUser is the username sent with a token credential; hosting
	// services accept any non-empty name beside a token.
	gitTokenUser = "x-access-token"
)

// gitAuthorization resolves the Git read credential for source.Git.
func gitAuthorization(live credentials.Live, settings credentialDefiner) func(string) (string, string, bool, error) {
	return func(string) (string, string, bool, error) {
		if settings == nil {
			return "", "", false, nil
		}
		internal, err := settings.InternalCredentials()
		if err != nil {
			return "", "", false, err
		}
		if internal.GitRead == nil {
			return "", "", false, nil
		}
		ref := *internal.GitRead
		cfg, err := live.Config()
		if err != nil {
			return "", "", false, err
		}
		store, ok := cfg.Store(ref.Store)
		if !ok {
			return "", "", false, fmt.Errorf("credential store %q is not defined", ref.Store)
		}
		credential, ok := store.Declared(ref.Credential)
		if !ok {
			return "", "", false, fmt.Errorf("credential store %q declares no credential %q", ref.Store, ref.Credential)
		}
		if credential.Type != credentials.TypeToken && credential.Type != credentials.TypeBasic {
			return "", "", false, fmt.Errorf("credential %s is a %s credential; the Git read credential must be a token or basic credential", ref, credential.Type)
		}
		values, err := live.Internal(gitReadRole, ref, credential.Type)
		if err != nil {
			return "", "", false, err
		}
		if credential.Type == credentials.TypeToken {
			return gitTokenUser, values[credentials.FieldToken], true, nil
		}
		return values[credentials.FieldUsername], values[credentials.FieldPassword], true, nil
	}
}

// newGit builds the Git adapter with the control repo's Git read credential,
// if any. settings may be nil.
func newGit(workspace string, settings credentialDefiner, lookup config.LookupEnv, store *localdata.Store, out io.Writer) *source.Git {
	live := liveCredentials(workspace, settings, lookup, auditRecorder(store, out))
	return &source.Git{
		Root:          filepath.Join(workspace, "repositories"),
		Authorization: gitAuthorization(live, settings),
	}
}

// The registry login is the basic credential that images.push names, in an
// internal store. Only pushing uses it, and the controller resolves it: the
// engine is handed the result for one push.
const registryPushRole = "image-push"

type registryLogins struct{ live credentials.Live }

func (r registryLogins) RegistryLogin(_ context.Context, store, credential string) (string, string, error) {
	values, err := r.live.Internal(registryPushRole, credentials.Ref{Store: store, Credential: credential}, credentials.TypeBasic)
	if err != nil {
		return "", "", err
	}
	return values[credentials.FieldUsername], values[credentials.FieldPassword], nil
}
