package build

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func ensureRelative(path string) error {
	if filepath.IsAbs(path) || filepath.VolumeName(path) != "" {
		return fmt.Errorf("must be relative")
	}
	clean := filepath.Clean(path)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("must not escape the source tree")
	}
	return nil
}

func ensureWithin(root, target string) error {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return err
	}
	targetResolved, err := filepath.EvalSymlinks(targetAbs)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootResolved, targetResolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path %q escapes source tree", target)
	}
	return nil
}

func copyPath(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to copy symbolic link %q", source)
	}
	if info.IsDir() {
		if err := os.MkdirAll(destination, 0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyPath(filepath.Join(source, entry.Name()), filepath.Join(destination, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to copy non-regular file %q", source)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	mode := info.Mode().Perm()
	if err := os.Chmod(destination, mode); err != nil && !os.IsNotExist(err) {
		return err
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// listFiles describes the files under root, one "path (size)" line each.
func listFiles(root string) (string, error) {
	var listing strings.Builder
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(&listing, "  %s (%d bytes)\n", filepath.ToSlash(rel), info.Size())
		return nil
	})
	if err != nil {
		return "", err
	}
	if listing.Len() == 0 {
		return "  (no files)", nil
	}
	return listing.String(), nil
}

func hashDirectory(root string) (string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Git metadata differs between clones of the same commit, which
		// would give every build a new image tag.
		if path != root && entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symbolic link %q is not allowed in build context", path)
		}
		if path != root {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	hash := sha256.New()
	for _, path := range paths {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return "", err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		kind := "file"
		if info.IsDir() {
			kind = "dir"
		}
		if _, err := fmt.Fprintf(hash, "%s\x00%s\x00%o\x00", filepath.ToSlash(rel), kind, info.Mode().Perm()); err != nil {
			return "", err
		}
		if info.IsDir() {
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(hash, file); err != nil {
			file.Close()
			return "", err
		}
		if err := file.Close(); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func hashImageInput(contextDir, dockerfile, dockerfilePath string, platform ...string) (string, error) {
	contextHash, err := hashDirectory(contextDir)
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(dockerfile)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := fmt.Fprintf(hash, "%s\x00%s\x00", dockerfilePath, contextHash); err != nil {
		return "", err
	}
	if _, err := hash.Write(content); err != nil {
		return "", err
	}
	if len(platform) > 0 && platform[0] != "" {
		if _, err := fmt.Fprintf(hash, "\x00%s", platform[0]); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
