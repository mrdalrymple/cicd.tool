package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"app/internal/build"
)

// The columns of a build's output.
const (
	phaseColumn  = 10 // what a phase did, after its name
	outputColumn = 14 // a step's output, below its command
	detailColumn = 38 // what is known about a name to the left of it
	timeColumn   = 54
)

type style string

const (
	plain  style = ""
	bold   style = "1"
	dim    style = "2"
	red    style = "31"
	green  style = "32"
	yellow style = "33"
)

// sheet writes lines from top to bottom and never goes back. The end of a line
// is written only when the next one starts, so that something can still be added
// to the last one, such as how long it took.
type sheet struct {
	out   io.Writer
	color bool
	open  bool
	width int
	err   error
}

func (s *sheet) write(text string) {
	if _, err := io.WriteString(s.out, text); err != nil && s.err == nil {
		s.err = err
	}
}

// line starts a line, and add goes on with it.
func (s *sheet) line(column int, text string, as style) {
	s.end()
	s.open, s.width = true, 0
	if text == "" {
		return
	}
	s.write(strings.Repeat(" ", column))
	s.width = column
	s.add(text, as)
}

func (s *sheet) add(text string, as style) {
	text = printable(text, s.color)
	s.width += utf8.RuneCountInString(escapes.ReplaceAllString(text, ""))
	if s.color && as != plain && text != "" {
		text = "\x1b[" + string(as) + "m" + text + "\x1b[0m"
	} else if strings.Contains(text, "\x1b") {
		text += "\x1b[0m"
	}
	s.write(text)
}

// at goes on with a line from a column, or two spaces on if it is past that.
func (s *sheet) at(column int, text string, as style) {
	gap := max(column-s.width, 2)
	s.write(strings.Repeat(" ", gap))
	s.width += gap
	s.add(text, as)
}

func (s *sheet) end() {
	if s.open {
		s.write("\n")
		s.open = false
	}
}

// escapes are the sequences that terminals act on: those that start with CSI,
// those that start with OSC, and the short ones.
var escapes = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[ -/]*[0-Z\\\\^-~])")

var colorEscape = regexp.MustCompile(`^\x1b\[[0-9;:]*m$`)

// printable keeps a tool's output from moving the cursor or changing the
// terminal. Colors stay if they are wanted. A line that was overwritten, as a
// progress bar is, becomes what it was last.
func printable(text string, color bool) string {
	text = strings.TrimRight(text, "\r")
	if last := strings.LastIndexByte(text, '\r'); last >= 0 {
		text = text[last+1:]
	}
	text = escapes.ReplaceAllStringFunc(text, func(escape string) string {
		if color && colorEscape.MatchString(escape) {
			return escape
		}
		return ""
	})
	return strings.Map(func(char rune) rune {
		if char < ' ' && char != '\t' && !(color && char == '\x1b') || char == 0x7f {
			return -1
		}
		return char
	}, text)
}

// buildOutput shows a build in the terminal while it runs, in the order of the
// build page: inbox, stages, outbox. Everything also goes to the build's log,
// without colors, and with the output that --quiet leaves out.
type buildOutput struct {
	mu     sync.Mutex
	screen sheet
	log    sheet
	// early is the log until its file is known.
	early bytes.Buffer
	quiet bool
	// held is the output of the current step or image build that --quiet left out.
	held    []string
	dropped bool
	planned map[string]build.LocalStage
	stages  int
	stage   int
	// What is known about the running phase.
	phase  string
	filled bool // something is on the phase's first line already
	built  bool
}

// maxHeldLines is how much left-out output is shown when a stage fails.
const maxHeldLines = 500

func newBuildOutput(out io.Writer, quiet, color bool) *buildOutput {
	o := &buildOutput{quiet: quiet, screen: sheet{out: out, color: color}, planned: map[string]build.LocalStage{}}
	o.log.out = &o.early
	return o
}

// colorWanted reports whether the output is a terminal that shows colors.
func colorWanted(out io.Writer, noColor string) bool {
	file, ok := out.(*os.File)
	return ok && noColor == "" && term.IsTerminal(int(file.Fd())) && enableColor(file)
}

// logTo moves the log to its file.
func (o *buildOutput) logTo(file io.Writer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, o.log.err = o.early.WriteTo(file)
	o.log.out = file
}

// finish ends the last line, and returns why the log is incomplete, if it is.
func (o *buildOutput) finish() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.screen.end()
	o.log.end()
	return o.log.err
}

// both does the same to the terminal and the log.
func (o *buildOutput) both(do func(*sheet)) {
	do(&o.screen)
	do(&o.log)
}

func (o *buildOutput) line(column int, text string, as style) {
	o.both(func(s *sheet) { s.line(column, text, as) })
}

func (o *buildOutput) at(column int, text string, as style) {
	o.both(func(s *sheet) { s.at(column, text, as) })
}

func (o *buildOutput) blank() { o.line(0, "", plain) }

// Line writes a line that belongs to no stage.
func (o *buildOutput) Line(column int, text string, as style) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.line(column, text, as)
}

// Pair writes a line with something known about what it names.
func (o *buildOutput) Pair(column int, name, detail string, as style) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.line(column, name, as)
	if detail != "" {
		o.at(detailColumn, detail, dim)
	}
}

// Notice says something that the tool did by itself, such as starting Docker.
func (o *buildOutput) Notice(text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.phase != "" {
		o.content(text, yellow)
		return
	}
	o.line(2, text, yellow)
}

// Plan says which stages there are, and which of them will not run.
func (o *buildOutput) Plan(stages []build.LocalStage) {
	o.stages = len(stages)
	for _, stage := range stages {
		o.planned[stage.Name] = stage
	}
}

func (o *buildOutput) heading(stage string) {
	o.stage++
	o.blank()
	o.line(0, fmt.Sprintf("[%d/%d] ", o.stage, o.stages), dim)
	o.both(func(s *sheet) { s.add(stage, bold) })
	if platform := o.planned[stage].Platform; platform != "" {
		o.at(detailColumn, platform, dim)
	}
}

func (o *buildOutput) StageStarted(stage string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.heading(stage)
}

func (o *buildOutput) StageSkipped(stage, reason string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.heading(stage)
	if o.planned[stage].Skipped == "" {
		// It could have run, so it is not one that this machine has to skip.
		o.reason("not run: ", strings.TrimPrefix(reason, "run stopped after "))
		return
	}
	o.reason("skipped: ", reason)
}

// reason writes why something was left out, which may take several lines.
func (o *buildOutput) reason(what, reason string) {
	for index, line := range strings.Split(strings.TrimSpace(reason), "\n") {
		if index == 0 {
			o.line(2, "– "+what+line, yellow)
		} else {
			o.line(4, line, yellow)
		}
	}
}

// phaseNames are the names of a stage's phases on the build page.
var phaseNames = map[string]string{"container_setup": "agent", "inbox_transfer": "inbox", "stage_run": "run", "output_stashing": "outbox"}

func (o *buildOutput) PhaseStarted(phase string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.phase, o.filled, o.built = phase, false, false
	o.held, o.dropped = nil, false
	name := phaseNames[phase]
	if name == "" {
		name = phase
	}
	o.line(2, name, plain)
}

// content writes a line of the running phase, the first one after its name.
func (o *buildOutput) content(text string, as style) {
	if o.filled {
		o.line(phaseColumn, text, as)
		return
	}
	o.filled = true
	o.at(phaseColumn, text, as)
}

func (o *buildOutput) ImageBuilding(string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.built = true
	o.content("building the image", plain)
}

func (o *buildOutput) InboxFilled(item build.InboxItem) {
	o.mu.Lock()
	defer o.mu.Unlock()
	from := "stage " + item.Stage
	if item.Package != "" {
		from = item.Package + "@" + item.Version
	}
	o.content(item.Alias+"  ← "+from, plain)
}

func (o *buildOutput) StepStarted(step int, command string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.held, o.dropped = nil, false
	label := fmt.Sprintf("(%d) ", step)
	for index, line := range strings.Split(strings.TrimRight(command, "\n"), "\n") {
		if index == 0 {
			o.content(label+line, bold)
		} else {
			o.line(phaseColumn+len(label), line, bold)
		}
	}
}

func (o *buildOutput) Output(text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		o.log.line(outputColumn, line, plain)
		if !o.quiet {
			o.screen.line(outputColumn, line, plain)
			continue
		}
		if o.held = append(o.held, line); len(o.held) > maxHeldLines {
			o.held, o.dropped = o.held[1:], true
		}
	}
}

func (o *buildOutput) OutboxKept(files []build.OutputFile) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, file := range files {
		o.content(file.Path, plain)
		o.at(detailColumn, sizeText(file.Size), dim)
	}
}

func (o *buildOutput) PhaseFinished(phase build.StagePhaseRun) {
	o.mu.Lock()
	defer o.mu.Unlock()
	failed := phase.Status != "succeeded"
	if failed && o.quiet {
		if o.dropped {
			o.screen.line(outputColumn, "… the log has what came before this", dim)
		}
		for _, line := range o.held {
			o.screen.line(outputColumn, line, plain)
		}
	}
	o.held = nil
	switch {
	case failed:
		if !o.filled {
			o.content("failed", red)
		}
	case phase.Name == "container_setup" && o.built:
		o.content("image built, container started", plain)
	case phase.Name == "container_setup":
		o.content("image reused, container started", plain)
	case !o.filled:
		o.content("nothing", dim)
	}
	o.at(timeColumn, tookText(phase.FinishedAt.Sub(phase.StartedAt)), dim)
	o.phase = ""
}

func (o *buildOutput) StageFinished(stage build.StageRun) {
	o.mu.Lock()
	defer o.mu.Unlock()
	took := tookText(stage.FinishedAt.Sub(stage.StartedAt))
	if stage.Status == "succeeded" {
		o.line(2, "✓ "+took, green)
		return
	}
	o.line(2, "✗ "+stage.Status+" after "+took, red)
}

// Package says what became of a package that the pipeline publishes.
func (o *buildOutput) Package(made build.LocalPackage, digest string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	name := made.Name
	if made.Version != "" {
		name += "@" + made.Version
	}
	if made.NotMade != "" {
		o.line(2, "– "+name, yellow)
		o.at(detailColumn, "not made: "+made.NotMade, yellow)
		return
	}
	o.line(2, "✓ "+name, green)
	o.at(detailColumn, shortDigest(digest), dim)
}

func shortDigest(digest string) string {
	if kind, value, found := strings.Cut(digest, ":"); found && len(value) > 12 {
		return kind + ":" + value[:12]
	}
	return digest
}

// tookText is how long something took, in as much detail as matters.
func tookText(took time.Duration) string {
	if took < time.Minute {
		return fmt.Sprintf("%.1fs", took.Seconds())
	}
	took = took.Round(time.Second)
	if took < time.Hour {
		return fmt.Sprintf("%dm %ds", int(took.Minutes()), int(took.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(took.Hours()), int(took.Minutes())%60)
}

func sizeText(size int64) string {
	value, unit := float64(size), "B"
	for _, next := range []string{"KB", "MB", "GB", "TB"} {
		if value < 1000 {
			break
		}
		value, unit = value/1000, next
	}
	if unit == "B" || value >= 100 {
		return fmt.Sprintf("%.0f %s", value, unit)
	}
	return fmt.Sprintf("%.1f %s", value, unit)
}
