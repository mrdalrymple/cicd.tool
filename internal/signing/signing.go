// Package signing holds what the control repo says about signing files: the
// signers (how to sign), the signing profiles, and the certificates that
// pipelines ask for by ID (with what to sign). It runs nothing itself.
package signing

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"app/internal/credentials"
	"app/internal/imagename"
	"app/internal/pkgref"
)

// Settings is the control repo's top-level signing section.
type Settings struct {
	Signers map[string]Signer `yaml:"signers,omitempty"`
	// Profiles are the names certificates and signers may use, and
	// DefaultProfile the one every ordinary build signs with.
	Profiles       []string `yaml:"profiles,omitempty"`
	DefaultProfile string   `yaml:"default_profile,omitempty"`
	// Certificates are shared: a repository may use the ones it lists.
	Certificates map[string]Certificate `yaml:"certificates,omitempty"`
	// Promotions are the ways a finished build can be released, by name.
	Promotions map[string]Promotion `yaml:"promotions,omitempty"`
}

// RepositorySettings is the signing section of one repository's registration.
type RepositorySettings struct {
	// Use lists the shared certificates the repository's pipelines may ask for.
	Use []string `yaml:"use,omitempty"`
	// Certificates belong to this repository only.
	Certificates map[string]Certificate `yaml:"certificates,omitempty"`
	// Promotions are this repository's changes to the shared promotions.
	Promotions map[string]RepositoryPromotion `yaml:"promotions,omitempty"`
}

// Signer is a container that signs files, and how to run it.
type Signer struct {
	Container Container `yaml:"container"`
	Platform  string    `yaml:"platform"`
	// Directory is where the files are placed in the container, and where the
	// command starts; empty means the directory build stages use.
	Directory string `yaml:"directory,omitempty"`
	Command   string `yaml:"command"`
	// Adds are patterns for the names of files the signer may add.
	Adds []string `yaml:"adds,omitempty"`
	// Credentials are the "<store>/<id>" credentials for each profile, used by
	// certificates that name none.
	Credentials map[string][]string `yaml:"credentials,omitempty"`
}

// Container is where a signer's image comes from: a Dockerfile in the control
// repo, or an image pinned by digest.
type Container struct {
	Dockerfile string `yaml:"dockerfile,omitempty"`
	// Context is the build context; empty means the Dockerfile's directory.
	Context string `yaml:"context,omitempty"`
	Image   string `yaml:"image,omitempty"`
}

func (c Container) contextFolder() string {
	if c.Context != "" {
		return path.Clean(c.Context)
	}
	return path.Dir(path.Clean(c.Dockerfile))
}

// Certificate is what a certificate ID stands for.
type Certificate struct {
	Signer   string                        `yaml:"signer"`
	Profiles map[string]ProfileCertificate `yaml:"profiles"`
}

// ProfileCertificate is the real certificate used under one profile.
type ProfileCertificate struct {
	// Name is given to the signer, which knows what it means.
	Name string `yaml:"name"`
	// PublicCertificate is the certificate's file in the control repo. Its
	// fingerprint makes a renewed certificate a new build.
	PublicCertificate string `yaml:"public_certificate,omitempty"`
	// Credentials replace the signer's for this profile.
	Credentials []string `yaml:"credentials,omitempty"`
}

// Variables a signer's command receives. No credential may use these names.
const (
	EnvFiles       = "SIGN_FILES"
	EnvCertificate = "SIGN_CERTIFICATE"
	EnvProfile     = "SIGN_PROFILE"
	EnvVersion     = "SIGN_VERSION"
)

// Validate checks the shared settings. checkCredential reports a reference that
// a signer cannot use.
func (s Settings) Validate(checkCredential func(what string, ref credentials.Ref) error) error {
	for index, profile := range s.Profiles {
		if err := pkgref.ValidateProfile(profile); err != nil {
			return fmt.Errorf("signing.profiles: %w", err)
		}
		if profile == "none" {
			return fmt.Errorf(`signing.profiles: "none" marks packages that nothing signed; use another name`)
		}
		if slices.Contains(s.Profiles[:index], profile) {
			return fmt.Errorf("signing.profiles lists %q more than once", profile)
		}
	}
	if s.DefaultProfile != "" && !slices.Contains(s.Profiles, s.DefaultProfile) {
		return fmt.Errorf("signing.default_profile %q is not listed under signing.profiles", s.DefaultProfile)
	}
	if s.DefaultProfile == "" && (len(s.Signers) > 0 || len(s.Profiles) > 0 || len(s.Certificates) > 0 || len(s.Promotions) > 0) {
		return fmt.Errorf("signing.default_profile is required: it is the profile ordinary builds sign with")
	}
	for _, name := range sortedKeys(s.Signers) {
		if err := s.validateSigner("signing.signers."+name, name, s.Signers[name], checkCredential); err != nil {
			return err
		}
	}
	if err := s.validatePromotions(); err != nil {
		return err
	}
	return s.validateCertificates("signing.certificates", s.Certificates, checkCredential)
}

// ValidateRepository checks one repository's section against the shared settings.
func (s Settings) ValidateRepository(repository RepositorySettings, checkCredential func(string, credentials.Ref) error) error {
	for index, id := range repository.Use {
		if _, shared := s.Certificates[id]; !shared {
			return fmt.Errorf("signing.use: certificate %q is not defined under the top-level signing.certificates", id)
		}
		if _, own := repository.Certificates[id]; own {
			return fmt.Errorf("signing.use lists the shared certificate %q, and the repository defines its own %q; remove one or rename it", id, id)
		}
		if slices.Contains(repository.Use[:index], id) {
			return fmt.Errorf("signing.use lists %q more than once", id)
		}
	}
	for _, name := range sortedKeys(repository.Promotions) {
		if _, defined := s.Promotions[name]; !defined {
			return fmt.Errorf("signing.promotions: %q is not defined under the top-level signing.promotions", name)
		}
	}
	if err := s.validateTags(repository); err != nil {
		return err
	}
	return s.validateCertificates("signing.certificates", repository.Certificates, checkCredential)
}

func (s Settings) validateSigner(where, name string, signer Signer, checkCredential func(string, credentials.Ref) error) error {
	if err := imagename.ValidateName(name); err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	container := signer.Container
	switch {
	case (container.Dockerfile == "") == (container.Image == ""):
		return fmt.Errorf("%s.container needs either dockerfile or image", where)
	case container.Image != "":
		if container.Context != "" {
			return fmt.Errorf("%s.container.context only applies to a dockerfile", where)
		}
		if !pinnedImage.MatchString(container.Image) {
			return fmt.Errorf("%s.container.image %q must be pinned by digest (name@sha256:<64 hex digits>), so that a build records exactly what signed it", where, container.Image)
		}
	default:
		if err := relativePath(container.Dockerfile); err != nil {
			return fmt.Errorf("%s.container.dockerfile: %w", where, err)
		}
		if container.Context != "" {
			if err := relativePath(container.Context); err != nil {
				return fmt.Errorf("%s.container.context: %w", where, err)
			}
			if folder := container.contextFolder(); folder != "." && !strings.HasPrefix(path.Clean(container.Dockerfile), folder+"/") {
				return fmt.Errorf("%s.container.dockerfile must be inside its context", where)
			}
		}
		if container.contextFolder() == "." {
			return fmt.Errorf("%s.container: put the Dockerfile and its files in a folder of their own; "+
				"with the whole control repo as context, every change to it would make a new signer", where)
		}
	}
	switch signer.Platform {
	case "linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64":
	default:
		return fmt.Errorf("%s.platform %q must be linux or windows with amd64 or arm64, such as windows/amd64", where, signer.Platform)
	}
	if err := validateDirectory(signer.Platform, signer.Directory); err != nil {
		return fmt.Errorf("%s.directory: %w", where, err)
	}
	if strings.TrimSpace(signer.Command) == "" {
		return fmt.Errorf("%s.command is required", where)
	}
	for _, pattern := range signer.Adds {
		if _, err := path.Match(pattern, ""); err != nil || pattern == "" || strings.ContainsAny(pattern, `/\`) {
			return fmt.Errorf("%s.adds: %q must be a pattern for a file name, such as *.asc", where, pattern)
		}
	}
	for _, profile := range sortedKeys(signer.Credentials) {
		if err := s.validateProfile(profile); err != nil {
			return fmt.Errorf("%s.credentials: %w", where, err)
		}
		if err := validateCredentials(where+".credentials."+profile, signer.Credentials[profile], checkCredential); err != nil {
			return err
		}
	}
	return nil
}

func (s Settings) validateCertificates(where string, certificates map[string]Certificate, checkCredential func(string, credentials.Ref) error) error {
	for _, id := range sortedKeys(certificates) {
		here := where + "." + id
		if !ValidID(id) {
			return fmt.Errorf("%s: a certificate ID must be made of letters, numbers, dots, underscores and hyphens", here)
		}
		certificate := certificates[id]
		if _, exists := s.Signers[certificate.Signer]; !exists {
			return fmt.Errorf("%s.signer %q is not defined under signing.signers", here, certificate.Signer)
		}
		if len(certificate.Profiles) == 0 {
			return fmt.Errorf("%s.profiles must name the real certificate for at least one profile", here)
		}
		for _, profile := range sortedKeys(certificate.Profiles) {
			if err := s.validateProfile(profile); err != nil {
				return fmt.Errorf("%s.profiles: %w", here, err)
			}
			current := certificate.Profiles[profile]
			at := here + ".profiles." + profile
			if strings.TrimSpace(current.Name) == "" {
				return fmt.Errorf("%s.name is required", at)
			}
			if current.PublicCertificate != "" {
				if err := relativePath(current.PublicCertificate); err != nil {
					return fmt.Errorf("%s.public_certificate: %w", at, err)
				}
			}
			if err := validateCredentials(at+".credentials", current.Credentials, checkCredential); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s Settings) validateProfile(profile string) error {
	if !slices.Contains(s.Profiles, profile) {
		return fmt.Errorf("profile %q is not listed under signing.profiles", profile)
	}
	return nil
}

func validateCredentials(where string, names []string, check func(string, credentials.Ref) error) error {
	for _, name := range names {
		ref, err := credentials.ParseRef(name)
		if err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if err := check(where, ref); err != nil {
			return err
		}
	}
	return nil
}

// ValidID reports whether a certificate ID is usable.
func ValidID(id string) bool { return credentials.ValidID(id) }

var (
	pinnedImage      = regexp.MustCompile(`^[^\s@-][^\s@]*@sha256:[0-9a-f]{64}$`)
	windowsDirectory = regexp.MustCompile(`^[A-Za-z]:[\\/][^\\/:*?"<>|]`)
)

// validateDirectory accepts an absolute directory of the signer's platform. The
// files are mounted over it, so it can be neither the root nor the inbox.
func validateDirectory(platform, directory string) error {
	if directory == "" {
		return nil
	}
	clean := strings.ToLower(path.Clean(strings.ReplaceAll(directory, `\`, "/")))
	inbox := "/inbox"
	if strings.HasPrefix(platform, "windows/") {
		inbox = "c:/inbox"
		if !windowsDirectory.MatchString(directory) {
			return fmt.Errorf(`%q must be an absolute directory such as C:\files`, directory)
		}
	} else if !path.IsAbs(directory) || strings.Contains(directory, `\`) || clean == "/" {
		return fmt.Errorf("%q must be an absolute directory such as /files", directory)
	}
	if clean == inbox || strings.HasPrefix(clean, inbox+"/") || strings.Contains(directory, "..") {
		return fmt.Errorf("%q cannot be used for the files; choose a directory of its own", directory)
	}
	return nil
}

func relativePath(value string) error {
	clean := path.Clean(value)
	if strings.TrimSpace(value) == "" || path.IsAbs(value) || strings.ContainsAny(value, `\:`) ||
		clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%q must be a relative path inside the control repo, with forward slashes", value)
	}
	return nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
