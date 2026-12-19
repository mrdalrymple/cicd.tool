package execution

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// symlink is os.Symlink, replaceable in tests.
var symlink = os.Symlink

// symlinkAdvice says how to get past a refused link. On Windows creating one
// needs Developer Mode or elevation, which is what usually stops it.
func symlinkAdvice() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	return ". On Windows, creating symbolic links needs Developer Mode (Settings > System > For developers) or an elevated process; " +
		"otherwise run the controller on Linux, or have the stage avoid leaving links in its workspace"
}

// matchOutbox returns the names, in listing order, that any pattern matches. A
// pattern that matches a directory selects what is inside it too, because the
// archive of a directory includes its contents. `*` does not cross a slash.
func matchOutbox(names, patterns []string) ([]string, error) {
	var matched []string
	for _, name := range names {
		for _, pattern := range patterns {
			ok, err := path.Match(pattern, name)
			if err != nil {
				return nil, fmt.Errorf("outbox pattern %q: %w", pattern, err)
			}
			if ok {
				matched = append(matched, name)
				break
			}
		}
	}
	return matched, nil
}

// archiveDirectory writes the contents of dir as a tar stream, owned by root so
// that a stage running as root can use them. A Windows host has no executable
// bit, so every file is marked executable there, as a bind mount into a Linux
// container does.
func archiveDirectory(out io.Writer, dir string, windowsHost bool) error {
	writer := tar.NewWriter(out)
	err := filepath.WalkDir(dir, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(dir, current)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		link := ""
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if link, err = os.Readlink(current); err != nil {
				return err
			}
		case !info.Mode().IsRegular() && !info.IsDir():
			return nil // sockets, devices and the like cannot be copied
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relative)
		if info.IsDir() {
			header.Name += "/"
		}
		header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
		if windowsHost && !info.Mode().IsDir() && info.Mode()&fs.ModeSymlink == 0 {
			header.Mode = 0o755
		}
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(current)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(writer, file)
		return err
	})
	if err != nil {
		return fmt.Errorf("archive %s: %w", dir, err)
	}
	return writer.Close()
}

// extractArchive unpacks a tar stream into dest. The stream comes from a pod
// where stage code ran, so it is untrusted: a name that leaves dest, a link that
// points outside it, and a path that goes through a link are all refused, and
// anything but files, directories and relative symlinks inside dest is skipped.
func extractArchive(in io.Reader, dest string) error {
	reader := tar.NewReader(in)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(header.Name, "./"))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) || path.IsAbs(name) {
			return fmt.Errorf("archive entry %q is outside the workspace", header.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if err := makeParents(dest, filepath.Dir(target)); err != nil {
			return fmt.Errorf("archive entry %q: %w", header.Name, err)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := makeDirectory(target); err != nil {
				return fmt.Errorf("archive entry %q: %w", header.Name, err)
			}
		case tar.TypeReg:
			if err := writeFile(target, reader, header.FileInfo().Mode()); err != nil {
				return fmt.Errorf("archive entry %q: %w", header.Name, err)
			}
		case tar.TypeSymlink:
			resolved := path.Join(path.Dir(name), header.Linkname)
			if path.IsAbs(header.Linkname) || !filepath.IsLocal(filepath.FromSlash(resolved)) {
				return fmt.Errorf("archive entry %q is a link to %q, which is outside the workspace", header.Name, header.Linkname)
			}
			if err := removeIfPresent(target); err != nil {
				return fmt.Errorf("archive entry %q: %w", header.Name, err)
			}
			if err := symlink(filepath.FromSlash(header.Linkname), target); err != nil {
				return fmt.Errorf("the stage created a symbolic link %q to %q that cannot be copied back to this machine: %w%s",
					header.Name, header.Linkname, err, symlinkAdvice())
			}
		}
	}
}

// makeParents creates the directories from dest down to dir, refusing any that
// is a link, so that nothing is written through a link the archive created.
func makeParents(dest, dir string) error {
	relative, err := filepath.Rel(dest, dir)
	if err != nil {
		return err
	}
	if relative == "." {
		return nil
	}
	current := dest
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		if err := makeDirectory(current); err != nil {
			return err
		}
	}
	return nil
}

func makeDirectory(dir string) error {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return os.Mkdir(dir, 0o755)
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%s exists and is not a directory (links are not followed)", dir)
	}
	return nil
}

func removeIfPresent(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", target)
	}
	return os.Remove(target)
}

func writeFile(target string, content io.Reader, mode fs.FileMode) error {
	if err := removeIfPresent(target); err != nil {
		return err
	}
	perm := fs.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, content); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}
