package packagestore

import (
	"archive/tar"
	"archive/zip"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// cachedZip is the zip kept beside a version that is stored otherwise. It is
// no part of the version and may be deleted.
const cachedZip = "download.zip"

// root is the directory of a version, which holds its manifest.
func (e Entry) root() string { return filepath.Dir(e.Dir) }

func (e Entry) archivePath() string {
	return filepath.Join(e.root(), "archive."+e.Archive)
}

// visitor receives one file of a version and its contents.
type visitor func(File, fs.FileMode, io.Reader) error

// walk gives visit the files the manifest lists, or only the one named want,
// however they are stored, and fails if any differs from what was published.
func (e Entry) walk(ctx context.Context, want string, visit visitor) error {
	wanted := make(map[string]File, len(e.Files))
	for _, file := range e.Files {
		if !filepath.IsLocal(filepath.FromSlash(file.Path)) {
			return fmt.Errorf("package %s lists the unsafe path %q", e.Package, file.Path)
		}
		if want == "" || file.Path == want {
			wanted[file.Path] = file
		}
	}
	if want != "" && len(wanted) == 0 {
		return fmt.Errorf("%w: file %q", ErrNotFound, want)
	}
	// check visits one file and compares what it held with the manifest.
	check := func(file File, mode fs.FileMode, content io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// One byte more than listed shows that there is too much.
		counted := &hashingReader{reader: io.LimitReader(content, file.Size+1), hash: sha256.New()}
		if err := visit(file, mode, counted); err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, counted); err != nil {
			return fmt.Errorf("read %q of package %s: %w", file.Path, e.Package, err)
		}
		if counted.size != file.Size || hex.EncodeToString(counted.hash.Sum(nil)) != file.SHA256 {
			return fmt.Errorf("package %s in the store does not match its digest %s: %q differs", e.Package, e.Digest, file.Path)
		}
		delete(wanted, file.Path)
		return nil
	}

	var err error
	switch e.Archive {
	case "":
		err = e.walkFiles(wanted, check)
	case MethodZip:
		err = e.walkZip(wanted, check)
	case MethodTarZstd:
		err = e.walkTar(wanted, check)
	default:
		return fmt.Errorf("package %s is stored as %q, which this version cannot read", e.Package, e.Archive)
	}
	if err != nil {
		return err
	}
	for missing := range wanted {
		return fmt.Errorf("package %s in the store does not match its digest %s: %q is missing", e.Package, e.Digest, missing)
	}
	return nil
}

type hashingReader struct {
	reader io.Reader
	hash   hash.Hash
	size   int64
}

func (r *hashingReader) Read(buffer []byte) (int, error) {
	read, err := r.reader.Read(buffer)
	r.hash.Write(buffer[:read])
	r.size += int64(read)
	return read, err
}

func (e Entry) walkFiles(wanted map[string]File, check visitor) error {
	// In manifest order, so that archives made from this are reproducible.
	for _, file := range e.Files {
		if _, ok := wanted[file.Path]; !ok {
			continue
		}
		if err := checkFile(filepath.Join(e.Dir, filepath.FromSlash(file.Path)), file, check); err != nil {
			return err
		}
	}
	return nil
}

func checkFile(location string, file File, check visitor) error {
	content, err := os.Open(location)
	if err != nil {
		return err
	}
	defer content.Close()
	info, err := content.Stat()
	if err != nil {
		return err
	}
	return check(file, info.Mode(), content)
}

func (e Entry) walkZip(wanted map[string]File, check visitor) error {
	archive, err := zip.OpenReader(e.archivePath())
	if err != nil {
		return fmt.Errorf("open package %s: %w", e.Package, err)
	}
	defer archive.Close()
	for _, stored := range archive.File {
		file, ok := wanted[stored.Name]
		if !ok {
			continue
		}
		content, err := stored.Open()
		if err != nil {
			return fmt.Errorf("open %q of package %s: %w", stored.Name, e.Package, err)
		}
		if err := errors.Join(check(file, stored.Mode(), content), content.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (e Entry) walkTar(wanted map[string]File, check visitor) error {
	source, err := os.Open(e.archivePath())
	if err != nil {
		return fmt.Errorf("open package %s: %w", e.Package, err)
	}
	defer source.Close()
	decoder, err := zstd.NewReader(source, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return fmt.Errorf("open package %s: %w", e.Package, err)
	}
	defer decoder.Close()
	archive := tar.NewReader(decoder)
	// Stop as soon as everything wanted was read.
	for len(wanted) > 0 {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read package %s: %w", e.Package, err)
		}
		if file, ok := wanted[header.Name]; ok {
			if err := check(file, header.FileInfo().Mode(), archive); err != nil {
				return err
			}
		}
	}
	return nil
}

// Extract writes a version's files into a directory that does not hold them.
func (e Entry) Extract(ctx context.Context, destination string) error {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	return e.walk(ctx, "", func(file File, mode fs.FileMode, content io.Reader) error {
		target := filepath.Join(destination, filepath.FromSlash(file.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		// Keep the executable bit for consumers on the same kind of host.
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm()|0o444)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, content)
		return errors.Join(copyErr, out.Close())
	})
}

// ReadFile gives read the contents of one listed file.
func (e Entry) ReadFile(ctx context.Context, name string, read func(File, io.Reader) error) error {
	if name == "" {
		return fmt.Errorf("%w: file %q", ErrNotFound, name)
	}
	return e.walk(ctx, name, func(file File, _ fs.FileMode, content io.Reader) error {
		return read(file, content)
	})
}

// WriteZip writes all of a version's files as a zip.
func (e Entry) WriteZip(ctx context.Context, out io.Writer) error {
	return writeZip(out, 0, e.PublishedAt, func(add visitor) error {
		return e.walk(ctx, "", add)
	})
}

// writeZip writes a zip of the files that each passes to add.
func writeZip(out io.Writer, level int, modified time.Time, each func(add visitor) error) error {
	archive := zip.NewWriter(out)
	if level != 0 {
		archive.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
			return flate.NewWriter(w, level)
		})
	}
	if err := each(func(file File, mode fs.FileMode, content io.Reader) error {
		header := &zip.FileHeader{Name: file.Path, Method: zip.Deflate, Modified: modified}
		header.SetMode(mode)
		entry, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = io.Copy(entry, content)
		return err
	}); err != nil {
		return err
	}
	return archive.Close()
}

func writeTarZstd(out io.Writer, level int, modified time.Time, each func(add visitor) error) error {
	options := []zstd.EOption{}
	if level != 0 {
		options = append(options, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)))
	}
	compressor, err := zstd.NewWriter(out, options...)
	if err != nil {
		return err
	}
	archive := tar.NewWriter(compressor)
	err = each(func(file File, mode fs.FileMode, content io.Reader) error {
		if err := archive.WriteHeader(&tar.Header{
			Name: file.Path, Size: file.Size, Mode: int64(mode.Perm()), ModTime: modified,
			Typeflag: tar.TypeReg,
		}); err != nil {
			return err
		}
		_, err := io.Copy(archive, content)
		return err
	})
	// Close both even after a failure, to release the encoder.
	return errors.Join(err, archive.Close(), compressor.Close())
}

// writeArchive turns the loose files of a version being published into its
// archive.
func writeArchive(ctx context.Context, staged Entry, policy Policy, modified time.Time) error {
	out, err := os.OpenFile(staged.archivePath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	loose := staged
	loose.Archive = ""
	write := writeZip
	if staged.Archive == MethodTarZstd {
		write = writeTarZstd
	}
	err = write(out, policy.Level, modified, func(add visitor) error {
		return loose.walk(ctx, "", add)
	})
	return errors.Join(err, out.Close())
}

// zipLocks makes concurrent downloads of one version convert it once.
var zipLocks sync.Map

// Bundle returns a stored file holding all of a version in the form a download
// mode asks for, and its extension. An empty path means that no such file is
// kept, and the version is to be sent with WriteZip. wait is asked for a turn
// before a zip is made.
func (e Entry) Bundle(ctx context.Context, mode string, wait func(context.Context) (func(), error)) (path, extension string, err error) {
	if e.Archive == MethodZip || (mode == DownloadRaw && e.Archive != "") {
		return e.archivePath(), "." + e.Archive, nil
	}
	if mode != DownloadZipCached {
		return "", ".zip", nil
	}
	location := filepath.Join(e.root(), cachedZip)
	lock, _ := zipLocks.LoadOrStore(location, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	if _, err := os.Stat(location); err == nil {
		return location, ".zip", nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	release, err := wait(ctx)
	if err != nil {
		return "", "", err
	}
	defer release()
	// Written beside and renamed, so that no one reads part of it.
	temporary, err := os.CreateTemp(e.root(), tempPrefix)
	if err != nil {
		return "", "", fmt.Errorf("keep zip of package %s: %w", e.Package, err)
	}
	defer os.Remove(temporary.Name())
	// Others are waiting, so one request going away does not stop this.
	writeErr := e.WriteZip(context.WithoutCancel(ctx), temporary)
	if err := errors.Join(writeErr, temporary.Chmod(0o644), temporary.Close()); err != nil {
		return "", "", fmt.Errorf("zip package %s: %w", e.Package, err)
	}
	if err := os.Rename(temporary.Name(), location); err != nil {
		// Another process sharing the store may have just written it.
		if _, statErr := os.Stat(location); statErr != nil {
			return "", "", fmt.Errorf("keep zip of package %s: %w", e.Package, err)
		}
	}
	return location, ".zip", nil
}
