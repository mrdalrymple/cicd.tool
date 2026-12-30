package signing

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"app/internal/imageargs"
)

// Resolved is everything needed to sign with one certificate ID in one profile.
type Resolved struct {
	ID      string
	Profile string
	// Certificate is the real certificate's name, and Fingerprint the SHA-256
	// of its public part, or "" when the control repo does not hold that.
	Certificate string
	Fingerprint string
	Credentials []string

	SignerName string
	Signer     Signer
	// Image is a pinned image. Otherwise Context holds a private copy of the
	// signer's build context on this host, Dockerfile its Dockerfile, and Hash
	// identifies the content of all of it together with the platform and the
	// build arguments that may change the image.
	Image      string
	Context    string
	Dockerfile string
	Hash       string
	Args       imageargs.Settings // the build arguments the Dockerfile declares
}

// Resolve looks up a certificate ID for a repository, under a profile or,
// when it is empty, the default one. root is the control repo's checkout; the
// signer's build context is copied to workspace, so later changes to the
// checkout do not reach the build. args are those offered to every image.
func (s Settings) Resolve(repository RepositorySettings, id, profile, root, workspace string, args imageargs.Settings) (Resolved, error) {
	certificate, found := repository.Certificates[id]
	if !found {
		shared, exists := s.Certificates[id]
		if !exists {
			return Resolved{}, fmt.Errorf("the control repo defines no signing certificate %q for this repository; "+
				"add it to the repository's signing.certificates, or define a shared one and list it under the repository's signing.use", id)
		}
		for _, used := range repository.Use {
			found = found || used == id
		}
		if !found {
			return Resolved{}, fmt.Errorf("this repository may not use the shared signing certificate %q; list it under the repository's signing.use in the control repo", id)
		}
		certificate = shared
	}
	if profile == "" {
		profile = s.DefaultProfile
	}
	real, exists := certificate.Profiles[profile]
	if !exists {
		return Resolved{}, fmt.Errorf("the control repo's signing certificate %q has no entry for profile %q, which this build signs with", id, profile)
	}
	signer := s.Signers[certificate.Signer]
	resolved := Resolved{
		ID: id, Profile: profile, Certificate: real.Name, Credentials: real.Credentials,
		SignerName: certificate.Signer, Signer: signer, Image: signer.Container.Image,
	}
	if len(resolved.Credentials) == 0 {
		resolved.Credentials = signer.Credentials[profile]
	}
	var err error
	if real.PublicCertificate != "" {
		if resolved.Fingerprint, err = fingerprint(filepath.Join(root, filepath.FromSlash(real.PublicCertificate))); err != nil {
			return Resolved{}, fmt.Errorf("public certificate of %q for profile %q: %w", id, profile, err)
		}
	}
	if resolved.Image != "" {
		return resolved, nil
	}
	dockerfile := path.Clean(signer.Container.Dockerfile)
	folder := signer.Container.contextFolder()
	resolved.Context = filepath.Join(workspace, certificate.Signer)
	if resolved.Hash, err = copyContext(filepath.Join(root, filepath.FromSlash(folder)), resolved.Context, signer.Platform); err != nil {
		return Resolved{}, fmt.Errorf("signer %q: %w", certificate.Signer, err)
	}
	inside := strings.TrimPrefix(dockerfile, folder+"/")
	resolved.Dockerfile = filepath.Join(resolved.Context, filepath.FromSlash(inside))
	if info, err := os.Stat(resolved.Dockerfile); err != nil || !info.Mode().IsRegular() {
		return Resolved{}, fmt.Errorf("signer %q: Dockerfile %q does not exist in the control repo", certificate.Signer, dockerfile)
	}
	// Two signers may share a context and differ in their Dockerfile.
	sum := sha256.Sum256([]byte(resolved.Hash + "\x00" + inside))
	content, err := os.ReadFile(resolved.Dockerfile)
	if err != nil {
		return Resolved{}, fmt.Errorf("signer %q: %w", certificate.Signer, err)
	}
	resolved.Args = args.For(content)
	resolved.Hash = resolved.Args.Identity(hex.EncodeToString(sum[:]))
	return resolved, nil
}

// fingerprint is the SHA-256 of a certificate, in PEM or DER form.
func fingerprint(file string) (string, error) {
	content, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if block, _ := pem.Decode(content); block != nil {
		if block.Type != "CERTIFICATE" {
			return "", fmt.Errorf("the file holds a %s, not a certificate; never commit a private key", block.Type)
		}
		content = block.Bytes
	}
	certificate, err := x509.ParseCertificate(content)
	if err != nil {
		return "", fmt.Errorf("not a certificate in PEM or DER form: %w", err)
	}
	sum := sha256.Sum256(certificate.Raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// copyContext copies a build context, replacing any earlier copy, and returns a
// hash of its files' paths and contents and the platform. File modes are left
// out, because a Windows checkout does not have them.
func copyContext(source, destination, platform string) (string, error) {
	if err := os.RemoveAll(destination); err != nil {
		return "", err
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00", platform)
	err := filepath.WalkDir(source, func(current string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, current)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", filepath.ToSlash(relative))
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(current)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		fmt.Fprintf(hash, "%s\x00%d\x00", filepath.ToSlash(relative), info.Size())
		_, copyErr := io.Copy(io.MultiWriter(out, hash), in)
		if closeErr := out.Close(); copyErr == nil {
			copyErr = closeErr
		}
		return copyErr
	})
	if err != nil {
		return "", fmt.Errorf("copy its build context: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
