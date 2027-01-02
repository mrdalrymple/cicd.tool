package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"app/internal/build"
	"app/internal/product"
)

// outputFolder is the folder that --output names.
type outputFolder struct{ path string }

// outputMark is in the .gitignore of an output folder. It says that a build made
// the folder, and keeps its files out of the next build and out of Git.
const outputMark = "# Made by '" + product.Name + " build', which replaces packages and stages in this folder.\n*\n"

// openOutputFolder checks that a build may write to a folder, before it runs. It
// must not replace anything that it did not write.
func openOutputFolder(name string) (*outputFolder, error) {
	folder, err := filepath.Abs(name)
	if err != nil {
		return nil, fmt.Errorf("resolve output folder: %w", err)
	}
	entries, err := os.ReadDir(folder)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("open output folder: %w", err)
	}
	if len(entries) > 0 {
		mark, err := os.ReadFile(filepath.Join(folder, ".gitignore"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open output folder: %w", err)
		}
		if string(mark) != outputMark {
			return nil, fmt.Errorf("the output folder %q has files in it that no build put there; name a new or empty folder", folder)
		}
	}
	return &outputFolder{path: folder}, nil
}

// fill replaces what an earlier build wrote.
func (f *outputFolder) fill(ctx context.Context, builds *folderBuilds, local *build.LocalBuild, stages []build.StageRun, records []build.RunPackage) error {
	if err := os.MkdirAll(f.path, 0o755); err != nil {
		return fmt.Errorf("create output folder: %w", err)
	}
	if err := os.WriteFile(filepath.Join(f.path, ".gitignore"), []byte(outputMark), 0o644); err != nil {
		return fmt.Errorf("mark output folder: %w", err)
	}
	for _, name := range []string{"packages", "stages"} {
		if err := os.RemoveAll(filepath.Join(f.path, name)); err != nil {
			return fmt.Errorf("replace earlier output: %w", err)
		}
	}
	for _, stage := range stages {
		if stage.Status != "succeeded" || stage.OutputHash == "" {
			continue
		}
		from, kept, err := local.StageOutput(ctx, stage)
		if err != nil || !kept {
			return errors.Join(fmt.Errorf("the outputs of stage %s are not there to copy", stage.Name), err)
		}
		if err := os.CopyFS(filepath.Join(f.path, "stages", stage.Name), os.DirFS(from)); err != nil {
			return fmt.Errorf("copy the outputs of stage %s: %w", stage.Name, err)
		}
	}
	for _, record := range records {
		if record.Role != build.PackagePublished {
			continue
		}
		loaded, err := builds.packages.Load(ctx, record.Package)
		if err != nil {
			return fmt.Errorf("copy package %s: %w", record.Package, err)
		}
		for _, entry := range loaded.Entries {
			if entry.Digest != record.Digest || entry.Commit != record.Commit {
				continue
			}
			if err := entry.Extract(ctx, filepath.Join(f.path, "packages", filepath.FromSlash(record.Package))); err != nil {
				return fmt.Errorf("copy package %s: %w", record.Package, err)
			}
			break
		}
	}
	return nil
}
