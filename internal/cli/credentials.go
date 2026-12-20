package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/product"
	"app/internal/source"
)

// The webhook secret is a token credential named webhook-secret. A control
// repo that does not define it gets this documented default: the existing
// environment variable, so current setups keep working. There is no other
// fallback.
const (
	webhookSecretCredential = "webhook-secret"
	webhookRole             = "webhook"
)

// credentialDefiner is what a control repo gives the credential resolver.
type credentialDefiner interface {
	CredentialDefinitions() ([]credentials.Definition, error)
}

// liveCredentials builds the resolver the controller uses. settings may be
// nil when no control repo is open; only the default definitions exist then.
func liveCredentials(workspace string, settings credentialDefiner, lookup config.LookupEnv, recorder credentials.Recorder) credentials.Live {
	return credentials.Live{
		Recorder: recorder,
		Providers: map[string]credentials.SecretProvider{
			credentials.ProviderEnv:     credentials.Environment{Lookup: lookup},
			credentials.ProviderBuiltin: builtinStore(workspace, lookup),
		},
		Definitions: func() ([]credentials.Definition, error) { return definitionsWithDefaults(settings) },
	}
}

// definitionsWithDefaults is the control repo's credentials plus the default
// webhook secret when the control repo does not define one.
func definitionsWithDefaults(settings credentialDefiner) ([]credentials.Definition, error) {
	var defs []credentials.Definition
	if settings != nil {
		var err error
		if defs, err = settings.CredentialDefinitions(); err != nil {
			return nil, err
		}
	}
	for _, def := range defs {
		if def.Name == webhookSecretCredential {
			return defs, nil
		}
	}
	return append(defs, credentials.Definition{
		Name: webhookSecretCredential, Type: credentials.TypeToken, Provider: credentials.ProviderEnv,
		Refs: map[string]string{credentials.FieldToken: product.EnvWebhookSecret},
	}), nil
}

// webhookSecret resolves the webhook secret for the controller.
func webhookSecret(live credentials.Live) (string, error) {
	values, err := live.Internal(webhookRole, webhookSecretCredential, credentials.TypeToken)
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

// The Git read credential is an optional credential named git-read. When the
// control repo defines it, the controller uses it for every clone and fetch of
// a repository over HTTP(S). When it does not, Git is left to the host's own
// configuration, as before; that is the documented behavior, not a fallback
// for a failed lookup.
const (
	gitReadCredential = "git-read"
	gitReadRole       = "git-read"
	// gitTokenUser is the username sent with a token credential; hosting
	// services accept any non-empty name beside a token.
	gitTokenUser = "x-access-token"
)

// gitAuthorization resolves the git-read credential for source.Git.
func gitAuthorization(live credentials.Live) func(string) (string, string, bool, error) {
	return func(string) (string, string, bool, error) {
		defs, err := live.Definitions()
		if err != nil {
			return "", "", false, err
		}
		for _, def := range defs {
			if def.Name != gitReadCredential {
				continue
			}
			if def.Type != credentials.TypeToken && def.Type != credentials.TypeBasic {
				return "", "", false, fmt.Errorf("credential %q is a %s credential; the Git read credential must be a token or basic credential", gitReadCredential, def.Type)
			}
			values, err := live.Internal(gitReadRole, gitReadCredential, def.Type)
			if err != nil {
				return "", "", false, err
			}
			if def.Type == credentials.TypeToken {
				return gitTokenUser, values[credentials.FieldToken], true, nil
			}
			return values[credentials.FieldUsername], values[credentials.FieldPassword], true, nil
		}
		return "", "", false, nil
	}
}

// newGit builds the Git adapter with the control repo's Git read credential,
// if any. settings may be nil.
func newGit(workspace string, settings credentialDefiner, lookup config.LookupEnv, store *localdata.Store, out io.Writer) *source.Git {
	live := liveCredentials(workspace, settings, lookup, auditRecorder(store, out))
	return &source.Git{
		Root:          filepath.Join(workspace, "repositories"),
		Authorization: gitAuthorization(live),
	}
}

// The registry login is the basic credential the control repo's images.push
// names. Only pushing uses it, and the controller resolves it: the engine is
// handed the result for one push.
const registryPushRole = "image-push"

type registryLogins struct{ live credentials.Live }

func (r registryLogins) RegistryLogin(_ context.Context, credential string) (string, string, error) {
	values, err := r.live.Internal(registryPushRole, credential, credentials.TypeBasic)
	if err != nil {
		return "", "", err
	}
	return values[credentials.FieldUsername], values[credentials.FieldPassword], nil
}
