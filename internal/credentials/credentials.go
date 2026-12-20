// Package credentials resolves named credentials from pluggable secret
// providers. The control repo declares each credential (name, type, provider,
// references, who may use it); values never appear in configuration, logs or
// build metadata. Only the controller resolves; consumers receive values.
package credentials

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// SecretProvider is the boundary to a secret store. ref is provider-specific:
// an environment variable name, a built-in store key, a CyberArk object, and so on.
type SecretProvider interface {
	Resolve(ref string) (string, error)
}

// Type says what a credential holds and how it is injected.
type Type string

const (
	TypeToken Type = "token" // one value
	TypeBasic Type = "basic" // username and password
	TypeFile  Type = "file"  // a generic file; injection as a file is not built yet
)

// Field names within a credential.
const (
	FieldToken    = "token"
	FieldUsername = "username"
	FieldPassword = "password"
	FieldContent  = "content"
)

// Fields lists the fields a credential of this type holds.
func (t Type) Fields() ([]string, error) {
	switch t {
	case TypeToken:
		return []string{FieldToken}, nil
	case TypeBasic:
		return []string{FieldUsername, FieldPassword}, nil
	case TypeFile:
		return []string{FieldContent}, nil
	}
	return nil, fmt.Errorf("unknown credential type %q (want token, basic or file)", t)
}

// Definition is one credential as declared in the control repo. It holds
// references, never values.
type Definition struct {
	Name     string `yaml:"-"`
	Type     Type   `yaml:"type"`
	Provider string `yaml:"provider"`
	// Refs maps a field to the provider reference for it. The built-in
	// provider derives "<name>/<field>" when a field has no reference.
	Refs map[string]string `yaml:"refs,omitempty"`
	// Allowed lists the repositories or pipelines that may request this
	// credential from a stage. Empty means nobody (default deny).
	Allowed []string `yaml:"allowed,omitempty"`
	// Env overrides the environment variable injected for a field.
	Env map[string]string `yaml:"env,omitempty"`
}

// Validate reports a malformed definition.
func (d Definition) Validate() error {
	if d.Name == "" {
		return fmt.Errorf("credential has no name")
	}
	fields, err := d.Type.Fields()
	if err != nil {
		return fmt.Errorf("credential %q: %w", d.Name, err)
	}
	if d.Provider == "" {
		return fmt.Errorf("credential %q has no provider", d.Name)
	}
	known := map[string]bool{}
	for _, f := range fields {
		known[f] = true
	}
	for field := range d.Refs {
		if !known[field] {
			return fmt.Errorf("credential %q: type %s has no field %q", d.Name, d.Type, field)
		}
	}
	for field := range d.Env {
		if !known[field] {
			return fmt.Errorf("credential %q: type %s has no field %q to name an environment variable for", d.Name, d.Type, field)
		}
	}
	return nil
}

// EnvName is the environment variable a field is injected as: the override, or
// <NAME>_<FIELD> with the name upper-cased and non-alphanumerics as underscores.
func (d Definition) EnvName(field string) string {
	if name := d.Env[field]; name != "" {
		return name
	}
	return envSafe(d.Name) + "_" + strings.ToUpper(field)
}

func envSafe(s string) string {
	b := []byte(strings.ToUpper(s))
	for i, c := range b {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '_'
		}
	}
	return string(b)
}

// Consumer says who asks for a credential. A stage consumer has Repo set; an
// internal consumer has only Role.
type Consumer struct {
	Role     string // internal flow, e.g. "webhook" or "git-read"
	Repo     string // repository URL
	RepoName string // repository full name, e.g. owner/name
	Pipeline string
	Stage    string
	RunID    string
}

func (c Consumer) String() string {
	if c.Role != "" {
		return "role " + c.Role
	}
	return fmt.Sprintf("repo %s pipeline %s stage %s run %s", c.Repo, c.Pipeline, c.Stage, c.RunID)
}

// Outcome of a resolve, for the audit trail.
const (
	OutcomeResolved = "resolved"
	OutcomeDenied   = "denied"
	OutcomeFailed   = "failed"
)

// Event is one audit record. It never contains a value.
type Event struct {
	Time       time.Time
	Credential string
	Consumer   Consumer
	Outcome    string
	Detail     string
}

// Recorder receives audit events. A nil Recorder discards them.
type Recorder interface {
	Record(Event)
}

// Resolver resolves definitions through providers.
type Resolver struct {
	providers map[string]SecretProvider
	defs      map[string]Definition
	recorder  Recorder
	now       func() time.Time
}

// NewResolver validates the definitions and builds a resolver. Every
// definition must name a registered provider.
func NewResolver(providers map[string]SecretProvider, defs []Definition, recorder Recorder) (*Resolver, error) {
	r := &Resolver{providers: providers, defs: map[string]Definition{}, recorder: recorder, now: time.Now}
	for _, d := range defs {
		if err := d.Validate(); err != nil {
			return nil, err
		}
		if _, dup := r.defs[d.Name]; dup {
			return nil, fmt.Errorf("credential %q is defined twice", d.Name)
		}
		if providers[d.Provider] == nil {
			return nil, fmt.Errorf("credential %q uses provider %q, which is not configured", d.Name, d.Provider)
		}
		r.defs[d.Name] = d
	}
	return r, nil
}

func (r *Resolver) record(name string, c Consumer, outcome, detail string) {
	if r.recorder != nil {
		r.recorder.Record(Event{Time: r.now(), Credential: name, Consumer: c, Outcome: outcome, Detail: detail})
	}
}

// resolveFields reads every field of a definition from its provider.
func (r *Resolver) resolveFields(d Definition) (map[string]string, error) {
	fields, _ := d.Type.Fields()
	provider := r.providers[d.Provider]
	values := make(map[string]string, len(fields))
	for _, field := range fields {
		ref := d.Refs[field]
		if ref == "" {
			if d.Provider == ProviderEnv {
				return nil, fmt.Errorf("credential %q: provider env needs a reference for field %q", d.Name, field)
			}
			ref = d.Name + "/" + field
		}
		value, err := provider.Resolve(ref)
		if err != nil {
			return nil, fmt.Errorf("credential %q field %q (provider %s): %w", d.Name, field, d.Provider, err)
		}
		values[field] = value
	}
	return values, nil
}

// Internal resolves a credential for a controller flow, which is trusted and
// not subject to the Allowed list. The caller names the role and the expected
// type; a mismatch is an error.
func (r *Resolver) Internal(role, name string, want Type) (map[string]string, error) {
	c := Consumer{Role: role}
	d, ok := r.defs[name]
	if !ok {
		r.record(name, c, OutcomeFailed, "not defined")
		return nil, fmt.Errorf("credential %q is not defined in the control repo", name)
	}
	if d.Type != want {
		r.record(name, c, OutcomeFailed, "wrong type")
		return nil, fmt.Errorf("credential %q is type %s, but %s needs type %s", name, d.Type, role, want)
	}
	values, err := r.resolveFields(d)
	if err != nil {
		r.record(name, c, OutcomeFailed, "unresolved")
		return nil, err
	}
	r.record(name, c, OutcomeResolved, "")
	return values, nil
}

// StageEnv resolves the named credentials for one stage and returns the
// environment variables to inject into that stage only. All credentials are
// resolved before any is returned: one failure fails the whole stage. A
// credential the consumer's repository or pipeline may not use is denied.
func (r *Resolver) StageEnv(c Consumer, names []string) (map[string]string, error) {
	env := map[string]string{}
	for _, name := range names {
		d, ok := r.defs[name]
		if !ok {
			r.record(name, c, OutcomeFailed, "not defined")
			return nil, fmt.Errorf("stage requests credential %q, which is not defined in the control repo", name)
		}
		if !d.allows(c) {
			r.record(name, c, OutcomeDenied, "not in allowed list")
			return nil, fmt.Errorf("credential %q may not be used by repo %q pipeline %q", name, c.Repo, c.Pipeline)
		}
		if d.Type == TypeFile {
			r.record(name, c, OutcomeFailed, "file injection not built")
			return nil, fmt.Errorf("credential %q is type file, which cannot be injected into a stage yet", name)
		}
		values, err := r.resolveFields(d)
		if err != nil {
			r.record(name, c, OutcomeFailed, "unresolved")
			return nil, err
		}
		for field, value := range values {
			key := d.EnvName(field)
			if _, taken := env[key]; taken {
				r.record(name, c, OutcomeFailed, "environment variable clash")
				return nil, fmt.Errorf("credential %q injects %s, which another requested credential already injects", name, key)
			}
			env[key] = value
		}
		r.record(name, c, OutcomeResolved, "")
	}
	return env, nil
}

func (d Definition) allows(c Consumer) bool {
	for _, a := range d.Allowed {
		if a != "" && (a == c.Repo || a == c.RepoName || a == c.Pipeline) {
			return true
		}
	}
	return false
}

// Names lists the defined credential names, sorted.
func (r *Resolver) Names() []string {
	names := make([]string, 0, len(r.defs))
	for n := range r.defs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Live resolves against the definitions as they are now. Definitions come from
// the control repo, which changes while the program runs, so each call reads
// them again instead of holding a resolver built at startup.
type Live struct {
	Providers   map[string]SecretProvider
	Definitions func() ([]Definition, error)
	Recorder    Recorder
}

func (l Live) resolver() (*Resolver, error) {
	defs, err := l.Definitions()
	if err != nil {
		return nil, fmt.Errorf("read credential definitions: %w", err)
	}
	return NewResolver(l.Providers, defs, l.Recorder)
}

// StageEnv is Resolver.StageEnv over the current definitions.
func (l Live) StageEnv(c Consumer, names []string) (map[string]string, error) {
	r, err := l.resolver()
	if err != nil {
		return nil, err
	}
	return r.StageEnv(c, names)
}

// Internal is Resolver.Internal over the current definitions.
func (l Live) Internal(role, name string, want Type) (map[string]string, error) {
	r, err := l.resolver()
	if err != nil {
		return nil, err
	}
	return r.Internal(role, name, want)
}
