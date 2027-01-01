package build

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"app/internal/credentials"
	"app/internal/imagename"
	"app/internal/packagestore"
	"app/internal/pipeline"
	"app/internal/signing"
)

// A signing stage runs no steps from the target repository. The tool runs a
// signer, a container the control repo defines, on the outputs of another
// stage. It is kept apart from ordinary stages because it differs in what
// matters: it holds signing credentials, it never sees the source, and what it
// may change is checked.

// Signing resolves certificate IDs; the control repo implements it.
type Signing interface {
	// ResolveSigning returns what each ID means for a repository, with the
	// signers' build contexts copied to workspace. An empty profile is that of
	// ordinary builds.
	ResolveSigning(ctx context.Context, repositoryURL string, ids []string, profile, workspace string) (map[string]signing.Resolved, error)
	// Promotions returns the promotions that are defined, by name.
	Promotions() (map[string]signing.Promotion, error)
	// SignerImageLocation is where the images of signers are named.
	SignerImageLocation(ctx context.Context) (imagename.Location, error)
}

// SignerCredentials resolves the credentials the control repo gives a signer.
type SignerCredentials interface {
	SignerEnv(consumer credentials.Consumer, names []string) (map[string]string, error)
}

// WorkspacePlacer is implemented by a stage runner that can place a stage's
// files in another directory of the container than build stages use. Signing
// stages need it; a runner without it cannot run them.
type WorkspacePlacer interface {
	// WithWorkspace returns the same runner with the workspace at directory;
	// empty means the usual one. An error says why signers cannot run there.
	WithWorkspace(directory string) (Docker, error)
}

// signingFilesName is the list of files to sign, in the read-only inbox.
const signingFilesName = "files.txt"

// resolveSigning looks up the certificates a pipeline signs with, once per run,
// and gives each signing stage its signer's platform. A failure is for the
// control repo to fix, not the target repository, so it holds the build.
func (s *Service) resolveSigning(ctx context.Context, repo Repository, prepared *preparedRun) error {
	var ids []string
	for _, name := range prepared.order {
		if sign := prepared.spec.Stages[name].Sign; sign != nil && !slices.Contains(ids, sign.Certificate) {
			ids = append(ids, sign.Certificate)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if s.Signing == nil {
		return fmt.Errorf("%w: the pipeline has a signing stage, but no control repo is configured to define its certificate", ErrInfrastructureUnavailable)
	}
	profile := ""
	if prepared.promotion != nil {
		profile = prepared.promotion.profile
	}
	resolved, err := s.Signing.ResolveSigning(ctx, repo.URL, ids, profile, filepath.Join(prepared.root, "signers"))
	if err != nil {
		return fmt.Errorf("%w: signing: %w", ErrInfrastructureUnavailable, err)
	}
	prepared.signing = resolved
	for name, stage := range prepared.spec.Stages {
		if stage.Sign != nil {
			stage.Platform = resolved[stage.Sign.Certificate].Signer.Platform
			prepared.spec.Stages[name] = stage
		}
	}
	return nil
}

// signingProfile is the profile recorded on what a run publishes.
func (p preparedRun) signingProfile() string {
	if p.promotion != nil {
		return p.promotion.profile // also when nothing was signed
	}
	for _, resolved := range p.signing {
		return resolved.Profile // one run signs with one profile
	}
	return packagestore.ProfileNone
}

// signerRunner returns the runner for a signer's container.
func (s *Service) signerRunner(platform, directory string) (Docker, error) {
	placer, ok := s.dockerForPlatform(platform).(WorkspacePlacer)
	if !ok {
		return nil, fmt.Errorf("this server's execution backend cannot run signing stages")
	}
	return placer.WithWorkspace(directory)
}

// executeSignStage signs the outputs of another stage and stores the result as
// this stage's outputs. As with executeStage, the container of a detached stage
// is still there when it returns, and the caller removes it.
func (s *Service) executeSignStage(ctx context.Context, root string, repo Repository, run Run, name string, stage pipeline.Stage, prepared preparedRun, outputs map[string]string, stageRun *StageRun) (outputHash, outputPath, containerID string, returnErr error) {
	resolved := prepared.signing[stage.Sign.Certificate]
	directory := filepath.Dir(stageSource(root, name))
	files, inbox := filepath.Join(directory, "files"), filepath.Join(directory, "inbox")
	upstream := outputs[stage.Sign.From]
	docker, err := s.signerRunner(stage.Platform, resolved.Signer.Directory)
	if err != nil {
		return "", "", "", err
	}
	remove := func() error {
		if containerID == "" || stageRun.detached {
			return nil
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		// Files the signer wrote may belong to another user, which would block
		// reading them and removing the run.
		err := docker.ReleaseWorkspace(cleanup, containerID)
		if err != nil {
			err = fmt.Errorf("release the signer's files: %w", err)
		}
		if removeErr := docker.Remove(cleanup, containerID); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove signer container: %w", removeErr))
		}
		containerID = ""
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, remove()) }()

	var env map[string]string
	var before map[string][sha256.Size]byte
	var selected []string
	if err := s.runStagePhase(ctx, stageRun, "container_setup", func() (string, error) {
		about := fmt.Sprintf("Signer %s, certificate %q (ID %s, profile %s), platform %s.",
			resolved.SignerName, resolved.Certificate, resolved.ID, resolved.Profile, stage.Platform)
		var err error
		// What needs no container is checked first.
		if before, err = fileDigests(upstream); err != nil {
			return about, fmt.Errorf("read the outputs of stage %q: %w", stage.Sign.From, err)
		}
		if selected, err = selectFiles(before, stage.Sign.Files, stage.Sign.From); err != nil {
			return about, buildFailure(err)
		}
		if env, err = s.signerEnv(repo, run, name, resolved); err != nil {
			return about, err
		}
		if err := docker.CheckBuildReadiness(ctx); err != nil {
			return about, fmt.Errorf("Docker engine for platform %q is unavailable: %w", stage.Platform, err)
		}
		if err := s.locateBeforeStart(ctx, docker, stageRun); err != nil {
			return about, err
		}
		image, detail, err := s.ensureSignerImage(ctx, docker, resolved, stageRun)
		about += detail
		if err != nil {
			return about, err
		}
		if err := copyPath(upstream, files); err != nil {
			return about, fmt.Errorf("copy the files to sign: %w", err)
		}
		if err := os.MkdirAll(inbox, 0o700); err != nil {
			return about, err
		}
		containerID, err = s.startStage(ctx, docker, stageRun, image, files, inbox)
		if err != nil {
			return about, fmt.Errorf("start signer container: %w", err)
		}
		return about, nil
	}); err != nil {
		return "", "", containerID, err
	}

	if err := s.runStagePhase(ctx, stageRun, "inbox_transfer", func() (string, error) {
		var list strings.Builder
		for _, file := range selected {
			if strings.HasPrefix(stage.Platform, "windows/") {
				file = strings.ReplaceAll(file, "/", `\`)
			}
			list.WriteString(file + "\n")
		}
		if err := os.WriteFile(filepath.Join(inbox, signingFilesName), []byte(list.String()), 0o600); err != nil {
			return "", fmt.Errorf("write the list of files to sign: %w", err)
		}
		stageRun.appendLog("inbox_transfer", "To sign, from stage "+stage.Sign.From+":\n"+list.String())
		return fmt.Sprintf("Files to sign: %d of %d.", len(selected), len(before)), nil
	}); err != nil {
		return "", "", containerID, err
	}

	if err := s.runStagePhase(ctx, stageRun, "stage_run", func() (string, error) {
		stageRun.appendLog("stage_run", "$ "+resolved.Signer.Command)
		live := s.LiveLogs.open(stageRun.RunID, stageRun.Name, "stage_run")
		defer live.close()
		_, _ = io.WriteString(live, "$ "+resolved.Signer.Command+"\n")
		// Only the credentials are masked: hiding the profile or the
		// certificate's name would make the log useless.
		secrets := env
		env = make(map[string]string, len(secrets)+4)
		for key, value := range secrets {
			env[key] = value
		}
		env[signing.EnvFiles] = stageInboxPath(stage.Platform, signingFilesName)
		env[signing.EnvCertificate] = resolved.Certificate
		env[signing.EnvProfile] = resolved.Profile
		env[signing.EnvVersion] = run.Version
		command := resolved.Signer.Command
		if strings.HasPrefix(stage.Platform, "windows/") {
			// PowerShell itself exits 0 when the last program it ran failed.
			command += "\nif ($LASTEXITCODE) { exit $LASTEXITCODE }"
		}
		// A signing stage that is interrupted runs again, so a server that stops
		// does not leave it running. It is still recorded where its container
		// would outlive a crash, because that container holds credentials.
		prepared.returns = false
		output, err := s.runSteps(ctx, docker, prepared, stageRun, stage.Platform, containerID, command, env, maskTo(live, secrets))
		stageRun.appendLog("stage_run", maskValues(output, secrets))
		if err != nil {
			// Not marked as a build failure: a signing service that is down says
			// nothing about these inputs, so the next trigger has to try again.
			return "", maskedError{message: fmt.Sprintf("signer %s: %s", resolved.SignerName, maskValues(err.Error(), secrets)), err: err}
		}
		return "The signer finished.", nil
	}); err != nil {
		return "", "", containerID, err
	}

	err = s.runStagePhase(ctx, stageRun, "output_stashing", func() (string, error) {
		// A signer in a pod changed the pod's copy of the files, which has to be
		// fetched, all of it: what it was not allowed to do is checked below.
		result, err := docker.CollectOutbox(ctx, containerID, []string{"*"})
		if err != nil {
			return "", fmt.Errorf("collect the signer's files: %w", err)
		}
		if result == "" {
			result = files // changed in place
		}
		if err := remove(); err != nil {
			return "", err
		}
		signed := filepath.Join(directory, "outbox")
		added, unchanged, err := collectSigned(upstream, result, signed, before, selected, resolved.Signer.Adds)
		if err != nil {
			return "", fmt.Errorf("signer %s: %w", resolved.SignerName, err)
		}
		if outputHash, outputPath, err = s.Artifacts.Store(ctx, stageOutputKey(run.ID, name), signed); err != nil {
			return "", fmt.Errorf("store stage outputs: %w", err)
		}
		listing, err := listFiles(signed)
		if err != nil {
			return "", fmt.Errorf("list stage outputs: %w", err)
		}
		stageRun.appendLog("output_stashing", listing)
		detail := fmt.Sprintf("Stored the outputs. Files the signer changed: %d; added: %d.", len(selected)-len(unchanged), len(added))
		if len(unchanged) > 0 {
			detail += " Listed but not changed: " + strings.Join(unchanged, ", ") + "."
		}
		return detail, nil
	})
	return outputHash, outputPath, containerID, err
}

// signerEnv resolves the signer's credentials.
func (s *Service) signerEnv(repo Repository, run Run, stage string, resolved signing.Resolved) (map[string]string, error) {
	if len(resolved.Credentials) == 0 {
		return nil, nil
	}
	if s.SignerCredentials == nil {
		return nil, fmt.Errorf("signer %s needs credentials %s but none are configured", resolved.SignerName, strings.Join(resolved.Credentials, ", "))
	}
	env, err := s.SignerCredentials.SignerEnv(credentials.Consumer{
		Repo: repo.URL, RepoName: repo.FullName, Stage: stage, RunID: run.ID,
	}, resolved.Credentials)
	if err != nil {
		return nil, err
	}
	for _, reserved := range []string{signing.EnvFiles, signing.EnvCertificate, signing.EnvProfile, signing.EnvVersion} {
		if _, taken := env[reserved]; taken {
			return nil, fmt.Errorf("a credential of signer %s would be given as %s, which is one of the signer's own settings; name it with env in the control repo", resolved.SignerName, reserved)
		}
	}
	return env, nil
}

// ensureSignerImage returns the image to run: a pinned one, which the engine
// pulls when it starts, or one built from the control repo if it is not there,
// and pushed if images are.
func (s *Service) ensureSignerImage(ctx context.Context, docker ImageBuilder, resolved signing.Resolved, stageRun *StageRun) (image, detail string, err error) {
	if resolved.Image != "" {
		return resolved.Image, " Image " + resolved.Image + ".", nil
	}
	location, err := s.Signing.SignerImageLocation(ctx)
	if err != nil {
		return "", "", fmt.Errorf("name signer image: %w", err)
	}
	if image, err = location.Reference(resolved.SignerName, resolved.Signer.Platform, resolved.Hash); err != nil {
		return "", "", fmt.Errorf("name signer image: %w", err)
	}
	if err := s.recordImageUse(ctx, image, resolved.Signer.Platform); err != nil {
		return "", "", err
	}
	exists, err := docker.ImageExists(ctx, image)
	if err != nil {
		return "", "", fmt.Errorf("check for existing signer image: %w", err)
	}
	detail = " Image already exists; reusing " + image + "."
	if exists {
		pushed, err := s.pushImages(ctx, docker, []string{image}, stageRun)
		return image, detail + pushed, err
	}
	err = s.buildImage(ctx, docker, resolved.Context, resolved.Dockerfile, image, map[string]string{
		ImageHashLabel:       resolved.Hash,
		ImageDockerfileLabel: path.Clean(resolved.Signer.Container.Dockerfile),
	}, resolved.Args, stageRun)
	if err != nil {
		return "", " Image not found; building " + image + ".", fmt.Errorf("build signer image: %w", err)
	}
	pushed, err := s.pushImages(ctx, docker, []string{image}, stageRun)
	return image, " Image not found; built " + image + "." + pushed, err
}

// selectFiles returns the files that match the patterns, sorted. Every pattern
// has to match, as for an outbox.
func selectFiles(files map[string][sha256.Size]byte, patterns []string, from string) ([]string, error) {
	chosen := map[string]bool{}
	for _, pattern := range patterns {
		matched := false
		for file := range files {
			if ok, err := path.Match(path.Clean(pattern), file); err != nil {
				return nil, fmt.Errorf("sign.files pattern %q: %w", pattern, err)
			} else if ok {
				chosen[file], matched = true, true
			}
		}
		if !matched {
			return nil, fmt.Errorf("sign.files pattern %q matched none of the outputs of stage %q", pattern, from)
		}
	}
	selected := sortedKeys(chosen)
	for _, file := range selected {
		// The list has one name per line, and signers pass the names on to
		// other programs, which could read a leading hyphen as an option.
		if strings.HasPrefix(file, "-") || strings.ContainsFunc(file, func(char rune) bool { return char < ' ' || char == 0x7f }) {
			return nil, fmt.Errorf("file %q cannot be signed: its name starts with a hyphen or has a control character", file)
		}
	}
	return selected, nil
}

// collectSigned checks what the signer did and assembles the stage's outputs in
// destination. Only the selected files may have changed and only files whose
// name matches adds may be new. The other files are taken from the original.
func collectSigned(original, signed, destination string, before map[string][sha256.Size]byte, selected, adds []string) (added, unchanged []string, err error) {
	after, err := fileDigests(signed)
	if err != nil {
		return nil, nil, fmt.Errorf("read the signed files: %w", err)
	}
	var problems []string
	for _, file := range sortedKeys(before) {
		digest, exists := after[file]
		listed := slices.Contains(selected, file)
		switch {
		case !exists:
			problems = append(problems, "removed "+file)
		case digest != before[file] && !listed:
			problems = append(problems, "changed "+file+", which it was not asked to sign")
		case digest == before[file] && listed:
			unchanged = append(unchanged, file)
		}
	}
	for _, file := range sortedKeys(after) {
		if _, existed := before[file]; existed {
			continue
		}
		if !slices.ContainsFunc(adds, func(pattern string) bool {
			ok, err := path.Match(pattern, path.Base(file))
			return err == nil && ok
		}) {
			problems = append(problems, "added "+file+", which its adds setting does not allow")
			continue
		}
		added = append(added, file)
	}
	if len(problems) > 0 {
		return nil, nil, fmt.Errorf("the result is not accepted, because it %s", strings.Join(problems, "; "))
	}
	if err := copyPath(original, destination); err != nil {
		return nil, nil, err
	}
	for _, file := range append(slices.Clone(selected), added...) {
		target := filepath.Join(destination, filepath.FromSlash(file))
		if err := replaceContent(filepath.Join(signed, filepath.FromSlash(file)), target); err != nil {
			return nil, nil, fmt.Errorf("collect %s: %w", file, err)
		}
	}
	return added, unchanged, nil
}

// replaceContent copies a file's content. A target that exists keeps its mode: a
// signer that writes a new file must not take the executable bit away.
func replaceContent(source, target string) error {
	info, err := os.Stat(target)
	if errors.Is(err, os.ErrNotExist) {
		return copyPath(source, target)
	}
	if err != nil {
		return err
	}
	if err := copyPath(source, target); err != nil {
		return err
	}
	return os.Chmod(target, info.Mode().Perm())
}

// fileDigests returns the content digest of every file under root by its
// slash-separated path. Anything but files and directories is an error.
func fileDigests(root string) (map[string][sha256.Size]byte, error) {
	digests := map[string][sha256.Size]byte{}
	err := filepath.WalkDir(root, func(current string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", filepath.ToSlash(relative))
		}
		file, err := os.Open(current)
		if err != nil {
			return err
		}
		defer file.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, file); err != nil {
			return err
		}
		digests[filepath.ToSlash(relative)] = [sha256.Size]byte(hash.Sum(nil))
		return nil
	})
	return digests, err
}
