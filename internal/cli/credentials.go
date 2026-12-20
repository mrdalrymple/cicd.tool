package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/product"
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
