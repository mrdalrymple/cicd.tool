package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/term"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/product"
)

func printSecretUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> secret set <store>/<id>[/<field>]
  `+product.Name+` -w <workspace> secret delete <store>/<id>[/<field>]
  `+product.Name+` -w <workspace> secret list

Values live in the encrypted files of the control repo's builtin credential
stores. <store> and <id> must be declared in the control repo (credential_stores);
a credential with several fields needs <field> (a basic credential has "username"
and "password"; a token's only field is "token"). 'set' reads the value from a
hidden prompt, or from standard input when it is piped; it is never echoed,
logged or taken from the command line. 'list' shows which fields have a value,
never the values. The control repo is read from its local checkout as it is.

Each builtin store is its own file, credentials-<store>.json. They share one key
unless the store sets its own (key.env or key.file): `+product.EnvMasterKey+` (base64, 32
bytes), or the file named by `+product.EnvMasterKeyFile+`, or master.key in the
workspace, which the first 'set' creates. Back that key up: without it the stored
values cannot be recovered.`)
}

// secretTarget resolves "<store>/<id>[/<field>]" against the control repo: the
// store must be builtin and declare the credential, and the field must exist.
func secretTarget(cfg credentials.Config, arg string) (credentials.StoreDefinition, credentials.Credential, string, error) {
	var none credentials.StoreDefinition
	parts := strings.Split(arg, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return none, credentials.Credential{}, "", fmt.Errorf("invalid credential %q; use <store>/<id> or <store>/<id>/<field>", arg)
	}
	store, ok := cfg.Store(parts[0])
	if !ok {
		return none, credentials.Credential{}, "", fmt.Errorf("credential store %q is not defined in the control repo", parts[0])
	}
	if store.Type != credentials.StoreBuiltin {
		return none, credentials.Credential{}, "", fmt.Errorf("credential store %q is a %s store, so its values are not set here", store.Name, store.Type)
	}
	cred, ok := store.Declared(parts[1])
	if !ok {
		return none, cred, "", fmt.Errorf("credential store %q declares no credential %q", store.Name, parts[1])
	}
	fields, _ := cred.Type.Fields()
	field := ""
	switch {
	case len(parts) == 3:
		field = parts[2]
	case len(fields) == 1:
		field = fields[0]
	default:
		return none, cred, "", fmt.Errorf("credential %s/%s is a %s credential; name a field: %s", store.Name, cred.ID, cred.Type, strings.Join(fields, ", "))
	}
	for _, f := range fields {
		if f == field {
			return store, cred, field, nil
		}
	}
	return none, cred, "", fmt.Errorf("credential %s/%s (%s) has no field %q; its fields are %s", store.Name, cred.ID, cred.Type, field, strings.Join(fields, ", "))
}

// openCredentialSettings opens the control repo from its local checkout.
func openCredentialSettings(workspacePath string, lookup config.LookupEnv) (credentialDefiner, error) {
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return nil, err
	}
	if !cfg.ControlRepoConfigured() {
		return nil, fmt.Errorf("control repo is not configured, and credentials are declared there; start '"+product.Name+" -w %s serve' to set one up, or set "+product.EnvControlRepo+" or "+product.EnvControlRepoURL, workspacePath)
	}
	repository, err := openControlRepo(cfg)
	if err != nil {
		return nil, err
	}
	return repository, nil
}

func runSecret(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printSecretUsage(out)
		return nil
	}
	workspace, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	if workspace, err = filepath.Abs(workspace); err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	settings, err := openCredentialSettings(workspace, lookup)
	if err != nil {
		return err
	}
	if args[0] == "set" {
		if _, err := rememberLocal(workspace, lookup); err != nil {
			return err
		}
	}
	return secretCommand(args, workspace, settings, in, out, lookup)
}

func secretCommand(args []string, workspace string, settings credentialDefiner, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	cfg, err := settings.CredentialConfig()
	if err != nil {
		return err
	}
	switch args[0] {
	case "set", "delete":
		if len(args) != 2 {
			return fmt.Errorf("usage: secret %s <store>/<id>[/<field>]", args[0])
		}
		def, cred, field, err := secretTarget(cfg, args[1])
		if err != nil {
			return err
		}
		store := builtinStore(workspace, def, lookup)
		ref := def.RefFor(cred, field)
		address := def.Name + "/" + cred.ID
		if args[0] == "delete" {
			if err := store.Delete(ref); err != nil {
				return err
			}
			fmt.Fprintf(out, "Deleted %s/%s.\n", address, field)
			return recordSecretChange(workspace, address, field, localdata.OutcomeDeleted)
		}
		value, err := readSecretValue(in, out, address+"/"+field)
		if err != nil {
			return err
		}
		if err := store.Set(ref, value); err != nil {
			return err
		}
		fmt.Fprintf(out, "Stored %s/%s.\n", address, field)
		return recordSecretChange(workspace, address, field, localdata.OutcomeSet)
	case "list":
		if len(args) != 1 {
			return errors.New("usage: secret list")
		}
		used, err := credentialLastUsed(workspace)
		if err != nil {
			return err
		}
		listed := false
		for _, def := range cfg.Stores {
			if def.Type != credentials.StoreBuiltin {
				continue
			}
			set, err := builtinStore(workspace, def, lookup).Refs()
			if err != nil {
				return err
			}
			ids := make([]string, 0, len(def.Credentials))
			for id := range def.Credentials {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				cred, _ := def.Declared(id)
				fields, _ := cred.Type.Fields()
				for _, field := range fields {
					listed = true
					state := "not set"
					if slices.Contains(set, def.RefFor(cred, field)) {
						state = "set"
					}
					usage := "never used"
					if at, ok := used[def.Name+"/"+id]; ok {
						usage = "last used " + at.Format("2006-01-02 15:04 UTC")
					}
					fmt.Fprintf(out, "%s/%s/%s  %s, %s\n", def.Name, id, field, state, usage)
				}
			}
		}
		if !listed {
			fmt.Fprintln(out, "The control repo declares no credentials in a builtin store.")
		}
		return nil
	}
	return fmt.Errorf("unknown secret command %q; run '"+product.Name+" secret --help'", args[0])
}

// readSecretValue reads the value without echo from a terminal, or the whole
// of piped standard input with one trailing newline removed.
func readSecretValue(in io.Reader, out io.Writer, ref string) (string, error) {
	var value string
	if file, ok := in.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		fmt.Fprintf(out, "Value for %s (hidden): ", ref)
		raw, err := term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", fmt.Errorf("read value: %w", err)
		}
		value = string(raw)
	} else {
		raw, err := io.ReadAll(io.LimitReader(in, 1<<20))
		if err != nil {
			return "", fmt.Errorf("read value: %w", err)
		}
		value = strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	}
	if value == "" {
		return "", errors.New("no value was provided")
	}
	return value, nil
}

// recordSecretChange writes the audit event for a set or delete. The value is
// already stored, so a failure here says so rather than hiding it.
func recordSecretChange(workspace, address, field, outcome string) error {
	db, _, err := openStore(workspace)
	if err != nil {
		return fmt.Errorf("the change was made but its audit event was not recorded: %w", err)
	}
	defer db.Close()
	event := credentials.Event{Credential: address, Outcome: outcome, Detail: "field " + field, Consumer: credentials.Consumer{Role: "cli"}}
	if err := db.RecordCredentialEvent(context.Background(), event); err != nil {
		return fmt.Errorf("the change was made but its audit event was not recorded: %w", err)
	}
	return nil
}

// credentialLastUsed reads when each credential was last resolved. A
// workspace with no database yet has no usage.
func credentialLastUsed(workspace string) (map[string]time.Time, error) {
	if _, err := os.Stat(filepath.Join(workspace, localdata.DatabaseFile)); os.IsNotExist(err) {
		return nil, nil
	}
	db, _, err := openStore(workspace)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.CredentialLastUsed(context.Background())
}
