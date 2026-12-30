package signing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"app/internal/credentials"
	"app/internal/imageargs"
)

const example = `
signers:
  windows:
    container: {dockerfile: signers/windows/Dockerfile}
    platform: windows/amd64
    directory: C:\files
    command: C:\signer\sign.ps1
    adds: ["*.asc"]
    credentials:
      preprod: [signing/preprod]
      production: [signing/production]
profiles: [preprod, production]
default_profile: preprod
certificates:
  shared:
    signer: windows
    profiles:
      preprod: {name: Shared Preprod}
`

func parse(t *testing.T, text string) Settings {
	t.Helper()
	var settings Settings
	decoder := yaml.NewDecoder(strings.NewReader(text))
	decoder.KnownFields(true)
	if err := decoder.Decode(&settings); err != nil {
		t.Fatal(err)
	}
	return settings
}

func anyCredential(string, credentials.Ref) error { return nil }

func TestValidateNamesWhatIsWrong(t *testing.T) {
	if err := parse(t, example).Validate(anyCredential); err != nil {
		t.Fatal(err)
	}
	if err := (Settings{}).Validate(anyCredential); err != nil {
		t.Fatalf("no signing section: %v", err)
	}
	for name, change := range map[string]struct{ from, to, want string }{
		"undefined signer":         {"signer: windows", "signer: linux", `signer "linux" is not defined`},
		"undefined profile":        {"preprod: {name", "preprd: {name", `profile "preprd" is not listed`},
		"no default":               {"default_profile: preprod", "", "default_profile is required"},
		"reserved profile":         {"profiles: [preprod,", "profiles: [none, preprod,", `"none"`},
		"unpinned image":           {"dockerfile: signers/windows/Dockerfile", "image: signers/windows:3", "pinned by digest"},
		"whole repo as context":    {"signers/windows/Dockerfile", "Dockerfile", "folder of their own"},
		"escaping dockerfile":      {"signers/windows/Dockerfile", "../x/Dockerfile", "inside the control repo"},
		"wrong kind of path":       {`directory: C:\files`, "directory: /files", "absolute directory"},
		"files over the inbox":     {`directory: C:\files`, `directory: C:\Inbox`, "directory of its own"},
		"drive root":               {`directory: C:\files`, `directory: C:\`, "absolute directory"},
		"adds with a folder":       {"*.asc", "sub/*.asc", "file name"},
		"unknown platform":         {"windows/amd64", "darwin/arm64", "platform"},
		"malformed credential":     {"signing/preprod]", "preprod]", "<store>/<id>"},
		"certificate with no name": {"name: Shared Preprod", "", "name is required"},
	} {
		if !strings.Contains(example, change.from) {
			t.Fatalf("%s: the example has no %q", name, change.from)
		}
		err := parse(t, strings.Replace(example, change.from, change.to, 1)).Validate(anyCredential)
		if err == nil || !strings.Contains(err.Error(), change.want) {
			t.Errorf("%s: error = %v, want %q", name, err, change.want)
		}
	}
	denied := errors.New("not internal")
	if err := parse(t, example).Validate(func(string, credentials.Ref) error { return denied }); !errors.Is(err, denied) {
		t.Errorf("a credential the signer may not read: %v", err)
	}
}

func TestResolveKeepsRepositoriesApart(t *testing.T) {
	settings := parse(t, example)
	root := t.TempDir()
	write(t, root, "signers/windows/Dockerfile", "FROM x")
	write(t, root, "signers/windows/sign.ps1", "one")
	own := func(name string) RepositorySettings {
		return RepositorySettings{Certificates: map[string]Certificate{"release": {
			Signer: "windows", Profiles: map[string]ProfileCertificate{"preprod": {Name: name}},
		}}}
	}
	var args imageargs.Settings
	resolve := func(repository RepositorySettings, id string) (Resolved, error) {
		if err := settings.ValidateRepository(repository, anyCredential); err != nil {
			t.Fatal(err)
		}
		return settings.Resolve(repository, id, "", root, t.TempDir(), args)
	}
	first, err := resolve(own("Acme One"), "release")
	if err != nil {
		t.Fatal(err)
	}
	second, err := resolve(own("Acme Two"), "release")
	if err != nil {
		t.Fatal(err)
	}
	if first.Certificate != "Acme One" || second.Certificate != "Acme Two" || first.Profile != "preprod" ||
		first.Hash != second.Hash || first.Credentials[0] != "signing/preprod" {
		t.Fatalf("resolved = %+v and %+v", first, second)
	}
	if _, err := resolve(own("Acme One"), "shared"); err == nil || !strings.Contains(err.Error(), "signing.use") {
		t.Errorf("a shared certificate the repository does not list: %v", err)
	}
	if shared, err := resolve(RepositorySettings{Use: []string{"shared"}}, "shared"); err != nil || shared.Certificate != "Shared Preprod" {
		t.Errorf("a listed shared certificate = %+v, %v", shared, err)
	}
	if _, err := resolve(RepositorySettings{}, "missing"); err == nil || !strings.Contains(err.Error(), `defines no signing certificate "missing"`) {
		t.Errorf("an undefined certificate: %v", err)
	}
	production := RepositorySettings{Certificates: map[string]Certificate{"release": {
		Signer: "windows", Profiles: map[string]ProfileCertificate{"production": {Name: "Acme"}},
	}}}
	if _, err := resolve(production, "release"); err == nil || !strings.Contains(err.Error(), `no entry for profile "preprod"`) {
		t.Errorf("a certificate without the default profile: %v", err)
	}

	clash := own("Acme")
	clash.Use, clash.Certificates["shared"] = []string{"shared"}, clash.Certificates["release"]
	if err := settings.ValidateRepository(clash, anyCredential); err == nil || !strings.Contains(err.Error(), "remove one") {
		t.Errorf("one ID used and defined: %v", err)
	}

	// So does a build argument that its Dockerfile declares, but not the address
	// of a base registry.
	write(t, root, "signers/windows/Dockerfile", "ARG BASE=\nFROM ${BASE}x\nARG TOOL\n")
	withArgs := func(registry, tool string) Resolved {
		var err error
		if args, err = imageargs.New(map[string]string{"BASE": registry}, map[string]string{"TOOL": tool}); err != nil {
			t.Fatal(err)
		}
		resolved, err := resolve(own("Acme One"), "release")
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	one := withArgs("a.example", "1")
	if moved := withArgs("b.example", "1"); moved.Hash != one.Hash || moved.Args.All()["BASE"] != "b.example/" {
		t.Errorf("another base registry: %+v", moved)
	}
	if withArgs("a.example", "2").Hash == one.Hash {
		t.Error("another build argument did not change the signer")
	}
	args = imageargs.Settings{}
	if first, err = resolve(own("Acme One"), "release"); err != nil {
		t.Fatal(err)
	}

	// Any file of the signer's folder makes another signer; the rest does not.
	write(t, root, "repositories.yaml", "changed")
	if same, _ := resolve(own("Acme One"), "release"); same.Hash != first.Hash {
		t.Error("a change outside the signer's folder changed the signer")
	}
	write(t, root, "signers/windows/sign.ps1", "two")
	if changed, _ := resolve(own("Acme One"), "release"); changed.Hash == first.Hash {
		t.Error("a changed signing script did not change the signer")
	}
	if copied, err := os.ReadFile(filepath.Join(first.Context, "sign.ps1")); err != nil || string(copied) != "one" {
		t.Errorf("the build's copy of the signer = %q, %v; it must not follow the checkout", copied, err)
	}
}

func TestFingerprintIsTheCertificatesInEitherForm(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write(t, root, "a.cer", string(der))
	write(t, root, "a.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	write(t, root, "key.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	binary, err := fingerprint(filepath.Join(root, "a.cer"))
	if err != nil {
		t.Fatal(err)
	}
	if text, err := fingerprint(filepath.Join(root, "a.pem")); err != nil || text != binary {
		t.Errorf("PEM = %q, %v; DER = %q", text, err, binary)
	}
	if _, err := fingerprint(filepath.Join(root, "key.pem")); err == nil || !strings.Contains(err.Error(), "never commit a private key") {
		t.Errorf("a private key: %v", err)
	}
}

func write(t *testing.T, root, name, content string) {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
