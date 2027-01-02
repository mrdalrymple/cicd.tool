package source

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strconv"
	"strings"

	"app/internal/product"
	"app/internal/version"
)

// BuildVersion works out a commit's version from the mirror's history. Each
// commit along the first-parent line is read the way the build reads its own:
// its pipeline names the version file (or the default applies), and that file
// holds the version. So moving the file and updating the pipeline in the same
// commit keeps the count going, and an edit that leaves the version as it was
// does not reset it.
func (g *Git) BuildVersion(ctx context.Context, repositoryURL, commit string) (version.Build, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return version.Build{}, err
	}
	unlock := lockMirror(mirror)
	defer unlock()
	return g.historyVersion(ctx, mirror, commit, product.PipelineFile)
}

// historyVersion works out a commit's version from the history in a Git
// directory, in which pipelineFile is the pipeline.
func (g *Git) historyVersion(ctx context.Context, mirror, commit, pipelineFile string) (version.Build, error) {
	output, err := g.command(ctx, "--git-dir", mirror, "rev-list", "--first-parent", commit)
	if err != nil {
		return version.Build{}, fmt.Errorf("list the history of %s: %w: %s", commit, err, strings.TrimSpace(string(output)))
	}
	commits := strings.Fields(string(output))

	objects, err := g.openObjects(ctx, mirror)
	if err != nil {
		return version.Build{}, err
	}
	resolved, err := version.Resolve(commits, func(commit string) (version.Number, bool, error) {
		content, ok, err := objects.file(commit, pipelineFile)
		if err != nil || !ok {
			return version.Number{}, false, err
		}
		file, ok := version.FileFromPipeline(content)
		if !ok {
			return version.Number{}, false, nil
		}
		content, ok, err = objects.file(commit, file)
		if err != nil || !ok {
			return version.Number{}, false, err
		}
		number, parseErr := version.Parse(content)
		return number, parseErr == nil, nil
	})
	return resolved, errors.Join(err, objects.close())
}

// objectReader reads files at commits through one "git cat-file --batch"
// process, so walking a long history does not start a process per commit.
type objectReader struct {
	command *exec.Cmd
	input   io.WriteCloser
	output  *bufio.Reader
}

func (g *Git) openObjects(ctx context.Context, mirror string) (*objectReader, error) {
	executable := g.Executable
	if executable == "" {
		executable = "git"
	}
	command := exec.CommandContext(ctx, executable, "--git-dir", mirror, "cat-file", "--batch")
	command.Env = g.env
	input, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("start reading repository files: %w", err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("start reading repository files: %w", err)
	}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start reading repository files: %w", err)
	}
	return &objectReader{command: command, input: input, output: bufio.NewReader(output)}, nil
}

// file returns the content of name at commit, with ok false when the commit
// has no such file. A name that could not be a file in the tree is treated as
// absent: an old commit's pipeline is not validated.
func (r *objectReader) file(commit, name string) ([]byte, bool, error) {
	name = path.Clean(strings.TrimPrefix(name, "./"))
	if name == "." || name == ".." || strings.HasPrefix(name, "../") || path.IsAbs(name) ||
		strings.ContainsFunc(name, func(char rune) bool { return char < ' ' }) {
		return nil, false, nil
	}
	if _, err := fmt.Fprintf(r.input, "%s:%s\n", commit, name); err != nil {
		return nil, false, fmt.Errorf("read %s at %s: %w", name, commit, err)
	}
	header, err := r.output.ReadString('\n')
	if err != nil {
		return nil, false, fmt.Errorf("read %s at %s: %w", name, commit, err)
	}
	// A missing object's reply repeats the request, which may hold spaces, so
	// test how it ends before splitting it.
	if reply := strings.TrimRight(header, "\r\n"); strings.HasSuffix(reply, " missing") || strings.HasSuffix(reply, " ambiguous") {
		return nil, false, nil
	}
	fields := strings.Fields(header)
	if len(fields) != 3 {
		return nil, false, fmt.Errorf("read %s at %s: unexpected reply %q", name, commit, strings.TrimSpace(header))
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return nil, false, fmt.Errorf("read %s at %s: unexpected size in %q", name, commit, strings.TrimSpace(header))
	}
	// The content is followed by a line break.
	content := make([]byte, size+1)
	if _, err := io.ReadFull(r.output, content); err != nil {
		return nil, false, fmt.Errorf("read %s at %s: %w", name, commit, err)
	}
	if fields[1] != "blob" {
		return nil, false, nil
	}
	return content[:size], true, nil
}

func (r *objectReader) close() error {
	if err := r.input.Close(); err != nil {
		return fmt.Errorf("stop reading repository files: %w", err)
	}
	if err := r.command.Wait(); err != nil {
		return fmt.Errorf("stop reading repository files: %w", err)
	}
	return nil
}
