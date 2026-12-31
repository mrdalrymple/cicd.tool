package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"app/internal/config"
	"app/internal/localdata"
	"app/internal/packagestore"
	"app/internal/product"
)

func printPackageUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> package list [name]
  `+product.Name+` -w <workspace> package label <name>@<selector> <label>
  `+product.Name+` -w <workspace> package transfer <name> <repository-url>

Commands:
  list         Show published packages, their digests, commits and labels
  label        Add a label to a published package, or move it
  transfer     Let another repository publish a package name

A selector is what a pipeline's dependency version accepts: a label,
commit:<sha or unique prefix>, or sha256:<digest>.

The package store is <workspace>/packages unless package_store in the workspace
config or `+product.EnvPackageStore+` names another directory.`)
}

func runPackage(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printPackageUsage(out)
		return nil
	}
	command, args := args[0], args[1:]
	usage := func(text string) error {
		return fmt.Errorf("usage: "+product.Name+" -w <workspace> package %s", text)
	}
	var name, selector string
	switch command {
	case "list":
		if len(args) > 1 {
			return usage("list [name]")
		}
	case "label":
		var found bool
		if len(args) == 2 {
			name, selector, found = strings.Cut(args[0], "@")
		}
		if !found {
			return usage("label <name>@<selector> <label>")
		}
	case "transfer":
		if len(args) != 2 {
			return usage("transfer <name> <repository-url>")
		}
	default:
		return fmt.Errorf("unknown package command %q; run '"+product.Name+" package help'", command)
	}

	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	database, workspace, err := openWorkspace(workspacePath, lookup)
	if err != nil {
		return err
	}
	defer database.Close()
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	ctx := context.Background()
	packages := packagestore.Local{Root: cfg.PackageStoreDir()}
	reindex := func(name string) error {
		stored, err := packages.Load(ctx, name)
		if err != nil {
			return err
		}
		return database.IndexPackage(ctx, stored)
	}

	switch command {
	case "list":
		return listPackages(ctx, packages, database, args, out)
	case "label":
		entry, err := packages.Resolve(ctx, name, selector)
		if err != nil {
			return err
		}
		if err := packages.SetLabel(ctx, name, args[1], entry.Name); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s@%s now names %s from commit %s.\n", name, args[1], entry.Digest, entry.Commit)
		return reindex(name)
	default:
		if err := packages.Transfer(ctx, args[0], args[1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s can now be published by %s.\n", args[0], packagestore.RepositoryIdentity(args[1]))
		return reindex(args[0])
	}
}

func listPackages(ctx context.Context, store packagestore.Local, database *localdata.Store, args []string, out io.Writer) error {
	var packages []packagestore.Package
	if len(args) == 1 {
		one, err := store.Load(ctx, args[0])
		if err != nil {
			return err
		}
		if err := database.IndexPackage(ctx, one); err != nil {
			return err
		}
		packages = []packagestore.Package{one}
	} else {
		all, err := store.List(ctx)
		if err != nil {
			return err
		}
		if err := database.ReplacePackageIndex(ctx, all); err != nil {
			return err
		}
		packages = all
	}
	fmt.Fprintf(out, "Package store: %s\n", filepath.Clean(store.Root))
	if len(packages) == 0 {
		fmt.Fprintln(out, "No packages published.")
		return nil
	}
	for _, pkg := range packages {
		fmt.Fprintf(out, "%s\t%s\n", pkg.Name, pkg.Owner)
		labels := make(map[string][]string)
		for _, label := range pkg.Labels {
			labels[label.Entry] = append(labels[label.Entry], label.Name)
		}
		for _, entry := range pkg.Entries {
			names := labels[entry.Name]
			sort.Strings(names)
			fmt.Fprintf(out, "  %s\t%s\n    commit %s\t%s\tsigning profile %s\n", entry.Digest, strings.Join(names, ", "),
				entry.Commit, entry.PublishedAt.UTC().Format(time.RFC3339), entry.Profile)
			for _, origin := range entry.PromotedFrom {
				fmt.Fprintf(out, "    promoted from %s\tbuilt by run %s, promoted by run %s\n", origin.Entry, origin.RunID, origin.Promotion)
			}
		}
	}
	return nil
}

// indexPackages refreshes the database's record of the package store. The store
// is the source of truth, so a failure is reported without stopping startup.
func indexPackages(ctx context.Context, cfg config.Config, database *localdata.Store, out io.Writer) {
	packages, err := packagestore.Local{Root: cfg.PackageStoreDir()}.List(ctx)
	if err == nil {
		err = database.ReplacePackageIndex(ctx, packages)
	}
	if err != nil && out != nil {
		fmt.Fprintf(out, "[packages] Warning: could not index the package store: %v\n", err)
	}
}
