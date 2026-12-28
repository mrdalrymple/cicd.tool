// Package credentials resolves credentials from named stores. The control repo
// declares the stores (a type, who may read them, and the credentials each
// holds); values never appear in configuration, logs or build metadata. Only
// the controller resolves; consumers receive values.
//
// A credential is addressed as "<store>/<id>". A store is either internal
// (read only by the controller's own flows) or for pipelines (read by stages of
// the repositories that name it), never both, so a pipeline can never reach a
// controller secret.
package credentials

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"app/internal/product"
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

// Store types.
const (
	StoreBuiltin = "builtin" // the encrypted store in the workspace
	StoreEnv     = "env"     // environment variables of the controller
)

// Use says who may read a store.
type Use string

const (
	// UseInternal stores are read only by the controller's own flows.
	UseInternal Use = "internal"
	// UsePipelines stores are read by the stages of repositories that name them.
	UsePipelines Use = "pipelines"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidID reports whether a store name or credential id is usable. A slash is
// never part of one, because "<store>/<id>" is how they are addressed.
func ValidID(id string) bool { return identifier.MatchString(id) }

// Ref names one credential in one store.
type Ref struct {
	Store      string `yaml:"store" json:"store"`
	Credential string `yaml:"credential" json:"credential"`
}

func (r Ref) String() string { return r.Store + "/" + r.Credential }

// ParseRef reads "<store>/<id>".
func ParseRef(text string) (Ref, error) {
	store, id, ok := strings.Cut(text, "/")
	if !ok || !ValidID(store) || !ValidID(id) {
		return Ref{}, fmt.Errorf("credential %q must be <store>/<id>, each made of letters, numbers, dots, underscores and hyphens", text)
	}
	return Ref{Store: store, Credential: id}, nil
}

// KeyConfig gives one built-in store its own encryption key, separate from the
// workspace's shared master key. Nothing falls back to the shared key.
type KeyConfig struct {
	// Env is the variable holding the base64 key.
	Env string `yaml:"env,omitempty"`
	// File is a file holding it; it is created on the first `secret set` when
	// absent and Env is not set.
	File string `yaml:"file,omitempty"`
}

// Credential is one credential a store holds. It declares what the value is,
// never the value.
type Credential struct {
	ID   string `yaml:"-"`
	Type Type   `yaml:"type"`
	// Refs maps a field to its key inside the store. The built-in store derives
	// "<id>/<field>". An env store derives the variable from its prefix and the
	// id; a ref names the variable instead (the prefix and namespace still
	// apply), and an internal env store with no prefix needs one per field.
	Refs map[string]string `yaml:"refs,omitempty"`
	// Env overrides the environment variable a stage receives for a field.
	Env map[string]string `yaml:"env,omitempty"`
}

// StoreDefinition is a credential store as declared in the control repo.
type StoreDefinition struct {
	Name string     `yaml:"-"`
	Type string     `yaml:"type"`
	Use  Use        `yaml:"use"`
	Key  *KeyConfig `yaml:"key,omitempty"`
	// Prefix (env stores) starts the name of every variable the store reads.
	// A pipelines store reads only inside the product's credential namespace,
	// so its prefix is required and the variable is
	// <namespace><prefix><name>; an internal store reads <prefix><name>.
	Prefix      string                `yaml:"prefix,omitempty"`
	Credentials map[string]Credential `yaml:"credentials,omitempty"`
}

// Validate reports a malformed store.
func (s StoreDefinition) Validate() error {
	if !ValidID(s.Name) {
		return fmt.Errorf("credential store name %q must be made of letters, numbers, dots, underscores and hyphens", s.Name)
	}
	switch s.Type {
	case StoreBuiltin, StoreEnv:
	case "":
		return fmt.Errorf("credential store %q has no type (want %s or %s)", s.Name, StoreBuiltin, StoreEnv)
	default:
		return fmt.Errorf("credential store %q has unknown type %q (want %s or %s)", s.Name, s.Type, StoreBuiltin, StoreEnv)
	}
	if s.Use != UseInternal && s.Use != UsePipelines {
		return fmt.Errorf("credential store %q: use must be %s or %s, not %q", s.Name, UseInternal, UsePipelines, s.Use)
	}
	if err := s.validatePrefix(); err != nil {
		return err
	}
	if s.Key != nil {
		if s.Type != StoreBuiltin {
			return fmt.Errorf("credential store %q: key only applies to a %s store", s.Name, StoreBuiltin)
		}
		if s.Key.Env == "" && s.Key.File == "" {
			return fmt.Errorf("credential store %q: key needs env or file", s.Name)
		}
		if strings.HasPrefix(s.Key.Env, product.EnvCredentialNamespace) {
			return fmt.Errorf("credential store %q: key.env %s is inside %s*, which pipeline env stores may read; use another name", s.Name, s.Key.Env, product.EnvCredentialNamespace)
		}
	}
	for id, c := range s.Credentials {
		c.ID = id
		if err := s.validateCredential(c); err != nil {
			return err
		}
	}
	return nil
}

var envPrefix = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func (s StoreDefinition) validatePrefix() error {
	if s.Type != StoreEnv {
		if s.Prefix != "" {
			return fmt.Errorf("credential store %q: prefix only applies to an %s store", s.Name, StoreEnv)
		}
		return nil
	}
	if s.Prefix == "" && s.Use == UsePipelines {
		return fmt.Errorf("credential store %q: a pipelines env store needs a prefix; it reads only %s<prefix>..., so a pipeline can never reach another variable", s.Name, product.EnvCredentialNamespace)
	}
	if s.Prefix != "" && !envPrefix.MatchString(s.Prefix) {
		return fmt.Errorf("credential store %q: prefix %q may only use letters, numbers and underscores", s.Name, s.Prefix)
	}
	return nil
}

// envSource is the variable an env store reads for one field.
func (s StoreDefinition) envSource(c Credential, field string) string {
	name := c.Refs[field]
	if name == "" {
		name = c.defaultName(field)
	}
	namespace := ""
	if s.Use == UsePipelines {
		namespace = product.EnvCredentialNamespace
	}
	return namespace + s.Prefix + name
}

func (s StoreDefinition) validateCredential(c Credential) error {
	if !ValidID(c.ID) {
		return fmt.Errorf("credential store %q: credential id %q must be made of letters, numbers, dots, underscores and hyphens", s.Name, c.ID)
	}
	fields, err := c.Type.Fields()
	if err != nil {
		return fmt.Errorf("credential %s/%s: %w", s.Name, c.ID, err)
	}
	known := map[string]bool{}
	for _, f := range fields {
		known[f] = true
	}
	for field := range c.Refs {
		if !known[field] {
			return fmt.Errorf("credential %s/%s: type %s has no field %q", s.Name, c.ID, c.Type, field)
		}
	}
	for field := range c.Env {
		if !known[field] {
			return fmt.Errorf("credential %s/%s: type %s has no field %q to name an environment variable for", s.Name, c.ID, c.Type, field)
		}
	}
	switch s.Type {
	case StoreEnv:
		for _, f := range fields {
			if c.Refs[f] == "" && s.Prefix == "" {
				return fmt.Errorf("credential %s/%s: an env store with no prefix needs refs.%s, the variable that holds it", s.Name, c.ID, f)
			}
			if source := s.envSource(c, f); !envName.MatchString(source) {
				return fmt.Errorf("credential %s/%s: field %q would read the variable %q, which is not a valid environment variable name", s.Name, c.ID, f, source)
			}
		}
	case StoreBuiltin:
		if len(c.Refs) > 0 {
			return fmt.Errorf("credential %s/%s: a builtin store keeps values under <id>/<field>, so refs does not apply", s.Name, c.ID)
		}
	}
	return nil
}

// Declared returns the credential with this id, if the store holds it.
func (s StoreDefinition) Declared(id string) (Credential, bool) {
	c, ok := s.Credentials[id]
	c.ID = id
	return c, ok
}

// RefFor is the key inside the store for one field of a credential.
func (s StoreDefinition) RefFor(c Credential, field string) string {
	if s.Type == StoreEnv {
		return s.envSource(c, field)
	}
	return c.ID + "/" + field
}

// EnvName is the environment variable a field is injected as: the override, or
// the default name.
func (c Credential) EnvName(field string) string {
	if name := c.Env[field]; name != "" {
		return name
	}
	return c.defaultName(field)
}

// defaultName is the id upper-cased with non-alphanumerics as underscores,
// followed by _<FIELD>; a token's only field adds nothing, so a token is just
// <ID>. It names both the variable a stage receives and, under an env store's
// prefix, the variable the store reads.
func (c Credential) defaultName(field string) string {
	if field == FieldToken {
		return envSafe(c.ID)
	}
	return envSafe(c.ID) + "_" + strings.ToUpper(field)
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

// Config is the control repo's credential stores and which stores each
// repository may read from its pipelines.
type Config struct {
	Stores []StoreDefinition
	// RepoStores returns the stores a repository (by URL) names; nil means none.
	RepoStores func(repoURL string) []string
}

// Store finds a store by name.
func (c Config) Store(name string) (StoreDefinition, bool) {
	for _, s := range c.Stores {
		if s.Name == name {
			return s, true
		}
	}
	return StoreDefinition{}, false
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

// Event is one audit record. It never contains a value. Credential is the
// "<store>/<id>" address.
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

// ProviderFor builds the provider that reads one store.
type ProviderFor func(StoreDefinition) (SecretProvider, error)

// Resolver resolves credentials through the providers of their stores.
type Resolver struct {
	cfg       Config
	providers ProviderFor
	recorder  Recorder
	now       func() time.Time
}

// NewResolver validates the configuration and builds a resolver.
func NewResolver(cfg Config, providers ProviderFor, recorder Recorder) (*Resolver, error) {
	seen := map[string]bool{}
	for _, s := range cfg.Stores {
		if err := s.Validate(); err != nil {
			return nil, err
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("credential store %q is defined twice", s.Name)
		}
		seen[s.Name] = true
	}
	return &Resolver{cfg: cfg, providers: providers, recorder: recorder, now: time.Now}, nil
}

func (r *Resolver) record(ref string, c Consumer, outcome, detail string) {
	if r.recorder != nil {
		r.recorder.Record(Event{Time: r.now(), Credential: ref, Consumer: c, Outcome: outcome, Detail: detail})
	}
}

// find returns the store and credential a reference names.
func (r *Resolver) find(ref Ref) (StoreDefinition, Credential, error) {
	store, ok := r.cfg.Store(ref.Store)
	if !ok {
		return store, Credential{}, fmt.Errorf("credential store %q is not defined in the control repo", ref.Store)
	}
	c, ok := store.Declared(ref.Credential)
	if !ok {
		return store, c, fmt.Errorf("credential store %q declares no credential %q", ref.Store, ref.Credential)
	}
	return store, c, nil
}

// resolveFields reads every field of a credential from its store.
func (r *Resolver) resolveFields(s StoreDefinition, c Credential) (map[string]string, error) {
	provider, err := r.providers(s)
	if err != nil {
		return nil, fmt.Errorf("credential store %q: %w", s.Name, err)
	}
	fields, _ := c.Type.Fields()
	values := make(map[string]string, len(fields))
	for _, field := range fields {
		value, err := provider.Resolve(s.RefFor(c, field))
		if err != nil {
			return nil, fmt.Errorf("credential %s/%s field %q (store type %s): %w", s.Name, c.ID, field, s.Type, err)
		}
		values[field] = value
	}
	return values, nil
}

// Internal resolves a credential for a controller flow. Only an internal store
// may be read this way, so a pipeline store cannot hold a controller secret by
// accident. The caller names the role and the expected type; a mismatch is an
// error.
func (r *Resolver) Internal(role string, ref Ref, want Type) (map[string]string, error) {
	c := Consumer{Role: role}
	address := ref.String()
	store, cred, err := r.find(ref)
	if err != nil {
		r.record(address, c, OutcomeFailed, "not defined")
		return nil, err
	}
	if store.Use != UseInternal {
		r.record(address, c, OutcomeDenied, "store is not internal")
		return nil, fmt.Errorf("credential store %q is for pipelines; %s may only read an internal store", ref.Store, role)
	}
	if cred.Type != want {
		r.record(address, c, OutcomeFailed, "wrong type")
		return nil, fmt.Errorf("credential %s is type %s, but %s needs type %s", address, cred.Type, role, want)
	}
	values, err := r.resolveFields(store, cred)
	if err != nil {
		r.record(address, c, OutcomeFailed, "unresolved")
		return nil, err
	}
	r.record(address, c, OutcomeResolved, "")
	return values, nil
}

// StageEnv resolves the requested "<store>/<id>" credentials for one stage and
// returns the environment variables to inject into that stage only. All are
// resolved before any is returned: one failure fails the whole stage. A store
// is readable only if it is for pipelines and the stage's repository names it.
func (r *Resolver) StageEnv(c Consumer, names []string) (map[string]string, error) {
	var granted []string
	if r.cfg.RepoStores != nil {
		granted = r.cfg.RepoStores(c.Repo)
	}
	return r.environment(c, names, "stage", func(store StoreDefinition) (string, error) {
		if store.Use != UsePipelines {
			return "store is internal", fmt.Errorf("credential store %q is internal and cannot be read by a pipeline", store.Name)
		}
		if !contains(granted, store.Name) {
			return "repository does not name the store", fmt.Errorf("repository %q does not use credential store %q; add it to that repository's credential_stores in the control repo", c.Repo, store.Name)
		}
		return "", nil
	})
}

// SignerEnv resolves the credentials the control repo gives a signer, for one
// signing stage. The controller asks for them, not the pipeline, so they must be
// in internal stores, which no stage can read. Like StageEnv it is all or none.
func (r *Resolver) SignerEnv(c Consumer, names []string) (map[string]string, error) {
	return r.environment(c, names, "signer", func(store StoreDefinition) (string, error) {
		if store.Use != UseInternal {
			return "store is not internal", fmt.Errorf("credential store %q is for pipelines; a signer may only read an internal store", store.Name)
		}
		return "", nil
	})
}

// environment resolves credentials into environment variables for who asks.
// allowed returns why a store may not be read, for the audit trail and as error.
func (r *Resolver) environment(c Consumer, names []string, who string, allowed func(StoreDefinition) (string, error)) (map[string]string, error) {
	env := map[string]string{}
	for _, name := range names {
		ref, err := ParseRef(name)
		if err != nil {
			r.record(name, c, OutcomeFailed, "malformed")
			return nil, fmt.Errorf("%s requests %w", who, err)
		}
		store, cred, err := r.find(ref)
		if err != nil {
			r.record(name, c, OutcomeFailed, "not defined")
			return nil, fmt.Errorf("%s requests credential %s: %w", who, name, err)
		}
		if detail, err := allowed(store); err != nil {
			r.record(name, c, OutcomeDenied, detail)
			return nil, err
		}
		if cred.Type == TypeFile {
			r.record(name, c, OutcomeFailed, "file injection not built")
			return nil, fmt.Errorf("credential %s is type file, which cannot be injected into a stage yet", name)
		}
		values, err := r.resolveFields(store, cred)
		if err != nil {
			r.record(name, c, OutcomeFailed, "unresolved")
			return nil, err
		}
		for field, value := range values {
			key := cred.EnvName(field)
			if _, taken := env[key]; taken {
				r.record(name, c, OutcomeFailed, "environment variable clash")
				return nil, fmt.Errorf("credential %s injects %s, which another requested credential already injects; name one of them with env", name, key)
			}
			env[key] = value
		}
		r.record(name, c, OutcomeResolved, "")
	}
	return env, nil
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// Names lists the "<store>/<id>" addresses that are declared, sorted.
func (r *Resolver) Names() []string {
	var names []string
	for _, s := range r.cfg.Stores {
		for id := range s.Credentials {
			names = append(names, s.Name+"/"+id)
		}
	}
	sort.Strings(names)
	return names
}

// Live resolves against the configuration as it is now. It comes from the
// control repo, which changes while the program runs, so each call reads it
// again instead of holding a resolver built at startup.
type Live struct {
	Config   func() (Config, error)
	Provider ProviderFor
	Recorder Recorder
}

func (l Live) resolver() (*Resolver, error) {
	cfg, err := l.Config()
	if err != nil {
		return nil, fmt.Errorf("read credential stores: %w", err)
	}
	return NewResolver(cfg, l.Provider, l.Recorder)
}

// StageEnv is Resolver.StageEnv over the current configuration.
func (l Live) StageEnv(c Consumer, names []string) (map[string]string, error) {
	r, err := l.resolver()
	if err != nil {
		return nil, err
	}
	return r.StageEnv(c, names)
}

// SignerEnv is Resolver.SignerEnv over the current configuration.
func (l Live) SignerEnv(c Consumer, names []string) (map[string]string, error) {
	r, err := l.resolver()
	if err != nil {
		return nil, err
	}
	return r.SignerEnv(c, names)
}

// Internal is Resolver.Internal over the current configuration.
func (l Live) Internal(role string, ref Ref, want Type) (map[string]string, error) {
	r, err := l.resolver()
	if err != nil {
		return nil, err
	}
	return r.Internal(role, ref, want)
}
