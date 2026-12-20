package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/product"
)

func printSecretUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> secret set <name>[/<field>]
  `+product.Name+` -w <workspace> secret delete <name>[/<field>]
  `+product.Name+` -w <workspace> secret list

Values live in the encrypted store in the workspace. 'set' reads the value from
a hidden prompt, or from standard input when it is piped; it is never echoed,
logged or taken from the command line. A token credential's field is "token"
(the default); a basic credential has "username" and "password". 'list' shows
which references have a value, never the values.

The key comes from `+product.EnvMasterKey+` (base64, 32 bytes), or the file named by
`+product.EnvMasterKeyFile+`, or master.key in the workspace, which the first 'set'
creates. Back that key up: without it the stored values cannot be recovered.`)
}

func builtinStore(workspace string, lookup config.LookupEnv) *credentials.Store {
	return credentials.OpenStore(workspace, credentials.KeySource{
		EnvKey:     product.EnvMasterKey,
		EnvKeyFile: product.EnvMasterKeyFile,
		Lookup:     lookup,
	})
}

// secretRef turns "name" or "name/field" into the store reference.
func secretRef(arg string) (string, error) {
	name, field, hasField := strings.Cut(arg, "/")
	if name == "" || strings.ContainsAny(name, " \t\\") || (hasField && field == "") {
		return "", fmt.Errorf("invalid credential reference %q; use <name> or <name>/<field>", arg)
	}
	if !hasField {
		field = credentials.FieldToken
	}
	return name + "/" + field, nil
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
	store := builtinStore(workspace, lookup)
	switch args[0] {
	case "set":
		if len(args) != 2 {
			return errors.New("usage: secret set <name>[/<field>]")
		}
		ref, err := secretRef(args[1])
		if err != nil {
			return err
		}
		value, err := readSecretValue(in, out, ref)
		if err != nil {
			return err
		}
		if err := store.Set(ref, value); err != nil {
			return err
		}
		fmt.Fprintf(out, "Stored %s.\n", ref)
		return nil
	case "delete":
		if len(args) != 2 {
			return errors.New("usage: secret delete <name>[/<field>]")
		}
		ref, err := secretRef(args[1])
		if err != nil {
			return err
		}
		if err := store.Delete(ref); err != nil {
			return err
		}
		fmt.Fprintf(out, "Deleted %s.\n", ref)
		return nil
	case "list":
		if len(args) != 1 {
			return errors.New("usage: secret list")
		}
		refs, err := store.Refs()
		if err != nil {
			return err
		}
		if len(refs) == 0 {
			fmt.Fprintln(out, "No credential values are set.")
		}
		for _, ref := range refs {
			fmt.Fprintf(out, "%s  set\n", ref)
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
