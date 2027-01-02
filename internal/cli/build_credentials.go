package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/term"

	"app/internal/build"
	"app/internal/credentials"
	"app/internal/source"
)

// asker asks a person for a line of text, without showing it if it is hidden.
type asker func(ctx context.Context, prompt string, hidden bool) (string, error)

// terminalAsker asks on the terminal, or fails when nobody can type there.
func terminalAsker(in io.Reader, out io.Writer) (asker, error) {
	file, ok := in.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return nil, fmt.Errorf("--ask needs a terminal to type in; set the credentials' environment variables instead")
	}
	terminal := int(file.Fd())
	return func(ctx context.Context, prompt string, hidden bool) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		state, err := term.GetState(terminal)
		if err != nil {
			return "", fmt.Errorf("read from the terminal: %w", err)
		}
		fmt.Fprint(out, prompt)
		type answer struct {
			text string
			err  error
		}
		answers := make(chan answer, 1)
		go func() {
			if hidden {
				text, err := term.ReadPassword(terminal)
				fmt.Fprintln(out)
				answers <- answer{string(text), err}
				return
			}
			text, err := readLine(file)
			answers <- answer{text, err}
		}()
		select {
		case got := <-answers:
			if got.err != nil {
				return "", fmt.Errorf("read from the terminal: %w", got.err)
			}
			return strings.TrimSpace(got.text), nil
		case <-ctx.Done():
			// The read cannot be stopped, but it must not leave typing hidden.
			_ = term.Restore(terminal, state)
			fmt.Fprintln(out)
			return "", ctx.Err()
		}
	}, nil
}

// readLine reads a line and nothing after it, which is the next question's.
func readLine(in io.Reader) (string, error) {
	var line []byte
	one := make([]byte, 1)
	for {
		if _, err := in.Read(one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return strings.TrimSuffix(string(line), "\r"), nil
		}
		line = append(line, one[0])
	}
}

// askForCredentials asks for every credential that the stages to run need, and
// saves them.
func askForCredentials(ctx context.Context, personal credentials.Personal, stages []build.LocalStage, workspace string, in io.Reader, out io.Writer, show *buildOutput) error {
	var names []string
	for _, stage := range stages {
		if stage.Skipped != "" {
			continue
		}
		for _, name := range stage.Credentials {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	show.Line(0, "", plain)
	if len(names) == 0 {
		show.Line(0, "No stage to run needs a credential.", dim)
		return nil
	}
	if err := checkVaultIsPrivate(ctx, personal.Saved, workspace); err != nil {
		return err
	}
	ask, err := terminalAsker(in, out)
	if err != nil {
		return err
	}
	show.Line(0, "CREDENTIALS", bold)
	show.Line(2, "Saved encrypted on this machine, for this repository only.", dim)
	show.both(func(s *sheet) { s.end() })
	return askEach(ctx, personal, names, ask, out)
}

// askEach asks for credentials by name. Enter keeps one that is saved.
func askEach(ctx context.Context, personal credentials.Personal, names []string, ask asker, out io.Writer) error {
	for _, name := range names {
		kind, fromEnvironment, err := personal.Find(name)
		if err != nil && !errors.Is(err, credentials.ErrNotSet) {
			return err
		}
		saved := err == nil
		if fromEnvironment {
			if !saved {
				return err // half a login, which a saved one cannot complete
			}
			fmt.Fprintf(out, "  %s: from the environment, which wins over a saved one\n", name)
			continue
		}
		prompt := fmt.Sprintf("  %s: [t]oken or [l]ogin? ", name)
		if saved {
			what := "token"
			if kind == credentials.TypeBasic {
				what = "login"
			}
			prompt = fmt.Sprintf("  %s: a %s is saved. Enter keeps it; new [t]oken or [l]ogin? ", name, what)
		}
		for kind = ""; kind == ""; {
			answer, err := ask(ctx, prompt, false)
			if err != nil {
				return err
			}
			switch strings.ToLower(answer) {
			case "t", "token":
				kind = credentials.TypeToken
			case "l", "login":
				kind = credentials.TypeBasic
			case "":
				if saved {
					kind = "keep"
				}
			}
		}
		if kind == "keep" {
			continue
		}
		fields, err := kind.Fields()
		if err != nil {
			return err
		}
		values := map[string]string{}
		for _, field := range fields {
			hidden := field != credentials.FieldUsername
			prompt := "    " + field + ": "
			if hidden {
				prompt = "    " + field + " (hidden): "
			}
			for values[field] == "" {
				if values[field], err = ask(ctx, prompt, hidden); err != nil {
					return err
				}
			}
		}
		if err := personal.Save(name, kind, values); err != nil {
			return err
		}
	}
	return nil
}

// checkVaultIsPrivate refuses to save credentials where Git would offer to add
// them to a repository.
func checkVaultIsPrivate(ctx context.Context, vault *credentials.Store, workspace string) error {
	top, names, err := source.Unignored(ctx, workspace, vault.Files()...)
	if err != nil {
		return fmt.Errorf("check that saved credentials stay out of Git: %w", err)
	}
	if len(names) == 0 {
		return nil
	}
	lines := make([]string, len(names))
	for index, name := range names {
		lines[index] = "  /" + name
	}
	return fmt.Errorf("credentials are not saved in %s, because Git does not ignore them there and they could be committed. Add this to %s first:\n%s",
		workspace, filepath.Join(top, ".gitignore"), strings.Join(lines, "\n"))
}
