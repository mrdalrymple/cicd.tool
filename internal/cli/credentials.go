package cli

import (
	"app/internal/config"
	"app/internal/credentials"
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
func liveCredentials(workspace string, settings credentialDefiner, lookup config.LookupEnv) credentials.Live {
	return credentials.Live{
		Providers: map[string]credentials.SecretProvider{
			credentials.ProviderEnv:     credentials.Environment{Lookup: lookup},
			credentials.ProviderBuiltin: builtinStore(workspace, lookup),
		},
		Definitions: func() ([]credentials.Definition, error) {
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
		},
	}
}

// webhookSecret resolves the webhook secret for the controller.
func webhookSecret(live credentials.Live) (string, error) {
	values, err := live.Internal(webhookRole, webhookSecretCredential, credentials.TypeToken)
	if err != nil {
		return "", err
	}
	return values[credentials.FieldToken], nil
}
