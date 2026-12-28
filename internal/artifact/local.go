package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Local struct {
	Root string
}

func (l Local) Store(ctx context.Context, key, source string) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	destination, err := l.path(key)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return "", "", fmt.Errorf("create artifact directory: %w", err)
	}
	if err := copyDirectory(source, destination); err != nil {
		return "", "", err
	}
	digest, err := digestDirectory(destination)
	if err != nil {
		return "", "", err
	}
	return digest, destination, nil
}

// Stored returns where a key's content is, if it still has the given digest. It
// reports false when the content is missing or has changed.
func (l Local) Stored(_ context.Context, key, digest string) (string, bool, error) {
	source, err := l.path(key)
	if err != nil {
		return "", false, err
	}
	if _, err := os.Stat(source); os.IsNotExist(err) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("read stored artifacts: %w", err)
	}
	if found, err := digestDirectory(source); err != nil || found != digest {
		return "", false, err
	}
	return source, true, nil
}

// CopyStored copies what is stored under one key to another, if its content
// still has the given digest, and returns the new location. It reports false,
// and writes nothing, when the stored content is missing or has changed.
func (l Local) CopyStored(ctx context.Context, from, to, digest string) (string, bool, error) {
	source, intact, err := l.Stored(ctx, from, digest)
	if err != nil || !intact {
		return "", false, err
	}
	copied, destination, err := l.Store(ctx, to, source)
	if err != nil {
		return "", false, err
	}
	if copied != digest {
		return "", false, fmt.Errorf("the copy of artifacts %q differs from the original", from)
	}
	return destination, true, nil
}

func (l Local) path(key string) (string, error) {
	if strings.TrimSpace(l.Root) == "" {
		return "", fmt.Errorf("artifact storage root is not configured")
	}
	clean := filepath.Clean(key)
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" || clean == ".." ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact key %q escapes storage root", key)
	}
	return filepath.Join(l.Root, clean), nil
}

func copyDirectory(source, destination string) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read artifact source: %w", err)
	}
	for _, entry := range entries {
		src := filepath.Join(source, entry.Name())
		dst := filepath.Join(destination, entry.Name())
		info, err := os.Lstat(src)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("artifact contains symbolic link %q", src)
		}
		if info.IsDir() {
			if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
				return err
			}
			if err := copyDirectory(src, dst); err != nil {
				return err
			}
			continue
		}
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		inErr, outErr := in.Close(), out.Close()
		if copyErr != nil {
			return copyErr
		}
		if inErr != nil {
			return inErr
		}
		if outErr != nil {
			return outErr
		}
	}
	return nil
}

func digestDirectory(root string) (string, error) {
	hash := sha256.New()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		kind := "file"
		if info.IsDir() {
			kind = "dir"
		}
		if _, err := fmt.Fprintf(hash, "%s\x00%s\x00%o\x00", filepath.ToSlash(rel), kind, info.Mode().Perm()); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		return "", fmt.Errorf("digest stored artifacts: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
