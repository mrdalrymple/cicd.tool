package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"app/internal/imageargs"
)

const (
	liveLogInterval = 2 * time.Second
	liveLogTimeout  = 30 * time.Second
	// maxPartialLine is how much of a line that has not ended is held back.
	maxPartialLine = 8 << 10

	truncationNotice = "[earlier output truncated]\n"
)

// LiveLogChunk is a part of a running phase's output. The chunks of a phase are
// numbered from 1; a number that is missing stands for output that was dropped.
type LiveLogChunk struct {
	RunID, Stage, Phase string
	Seq                 int
	Text                string
	// KeepFrom is the first chunk of the phase that is still to be kept.
	KeepFrom int
}

// LiveLogStore keeps the output of running phases. Saving a stage removes what
// it has of that stage. A chunk it already has is left as it is.
type LiveLogStore interface {
	SaveLiveLogs(context.Context, []LiveLogChunk) error
}

// LiveLogs saves the output of phases while they run. All phases of a process
// share one, which saves what is new in one transaction at an interval, so the
// number of transactions does not grow with the number of builds. A build waits
// for it only when a phase's output ends, and never fails because of it: the
// whole output is saved with the stage in any case.
type LiveLogs struct {
	store  LiveLogStore
	report func(error)
	every  time.Duration

	// saving is held while chunks are cut and saved. It is taken before mu.
	saving  sync.Mutex
	failing bool // whether the last save failed; guarded by saving

	mu      sync.Mutex
	streams map[*liveLog]struct{}
	running bool // whether the goroutine that saves is there; only while there are streams
}

// NewLiveLogs returns a LiveLogs that reports when saving starts to fail.
func NewLiveLogs(store LiveLogStore, report func(error)) *LiveLogs {
	return &LiveLogs{store: store, report: report, every: liveLogInterval, streams: map[*liveLog]struct{}{}}
}

// liveLog is the output of one phase.
type liveLog struct {
	logs              *LiveLogs
	run, stage, phase string

	pending []byte // guarded by logs.mu
	waiting int    // how much of pending the last cut left; guarded by logs.mu
	dropped bool   // whether output before pending was dropped; guarded by logs.mu

	// These are guarded by logs.saving.
	unsaved  *LiveLogChunk // cut, but not known to be saved
	seq      int           // the last number used
	keepFrom int
	sizes    []int // of the chunks from keepFrom to seq
	kept     int   // the sum of sizes
}

var _ io.Writer = (*liveLog)(nil)

// open starts the output of a phase. A nil LiveLogs returns nil, which ignores
// what is written to it.
func (l *LiveLogs) open(run, stage, phase string) *liveLog {
	if l == nil {
		return nil
	}
	stream := &liveLog{logs: l, run: run, stage: stage, phase: phase, keepFrom: 1}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.streams[stream] = struct{}{}
	if !l.running {
		l.running = true
		go l.saveAtInterval()
	}
	return stream
}

func (l *LiveLogs) saveAtInterval() {
	ticker := time.NewTicker(l.every)
	defer ticker.Stop()
	for range ticker.C {
		l.mu.Lock()
		streams := make([]*liveLog, 0, len(l.streams))
		for stream := range l.streams {
			streams = append(streams, stream)
		}
		if len(streams) == 0 {
			l.running = false
		}
		l.mu.Unlock()
		if len(streams) == 0 {
			return
		}
		l.save(streams, false)
	}
}

// save saves what is new in the streams; with all, also a line that has not
// ended. What could not be saved is tried again the next time.
func (l *LiveLogs) save(streams []*liveLog, all bool) {
	l.saving.Lock()
	defer l.saving.Unlock()
	var chunks []LiveLogChunk
	var cut []*liveLog
	for _, stream := range streams {
		// A chunk that failed keeps its text, since it may have been saved.
		if stream.unsaved == nil {
			stream.cut(all)
		}
		if stream.unsaved != nil {
			chunks = append(chunks, *stream.unsaved)
			cut = append(cut, stream)
		}
	}
	if len(chunks) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), liveLogTimeout)
	defer cancel()
	if err := l.store.SaveLiveLogs(ctx, chunks); err != nil {
		if !l.failing && l.report != nil {
			l.report(fmt.Errorf("save the output of running builds: %w", err))
		}
		l.failing = true
		return
	}
	l.failing = false
	for _, stream := range cut {
		stream.unsaved = nil
	}
}

// Write never blocks on the store and never fails.
func (s *liveLog) Write(text []byte) (int, error) {
	if s == nil {
		return len(text), nil
	}
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	s.pending = append(s.pending, text...)
	if excess := len(s.pending) - maxPhaseLog; excess > 0 {
		if end := bytes.IndexByte(s.pending[excess:], '\n'); end >= 0 {
			excess += end + 1
		}
		s.pending = append([]byte(nil), s.pending[excess:]...)
		s.dropped = true
	}
	return len(text), nil
}

// close saves the rest, trying once. No more is saved once it returns, so that saving the
// stage afterwards leaves nothing behind.
func (s *liveLog) close() { s.end(false) }

// end is close, but with discard it saves nothing more: another process may
// already be saving the output of the same phase.
func (s *liveLog) end(discard bool) {
	if s == nil {
		return
	}
	s.logs.mu.Lock()
	delete(s.logs.streams, s)
	s.logs.mu.Unlock()
	if !discard {
		s.logs.save([]*liveLog{s}, true)
	}
	s.logs.saving.Lock()
	defer s.logs.saving.Unlock()
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	s.pending, s.unsaved = nil, nil
}

// cut makes the next chunk of what was written, up to the last full line. A line
// that did not grow since the last cut is included, since it may be a question
// that the command waits at.
func (s *liveLog) cut(all bool) {
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	defer func() { s.waiting = len(s.pending) }()
	end := bytes.LastIndexByte(s.pending, '\n') + 1
	stuck := end == 0 && len(s.pending) == s.waiting
	if all {
		end = len(s.pending)
	} else if stuck || len(s.pending)-end > maxPartialLine {
		end = len(s.pending)
		// Leave a character whose last bytes have not arrived.
		for back := 1; back < utf8.UTFMax && back < end; back++ {
			if start := end - back; utf8.RuneStart(s.pending[start]) {
				if !utf8.FullRune(s.pending[start:]) {
					end = start
				}
				break
			}
		}
	}
	if end == 0 {
		return
	}
	if s.dropped {
		s.dropped = false
		s.seq++
		s.sizes = append(s.sizes, 0)
	}
	s.seq++
	s.sizes = append(s.sizes, end)
	s.kept += end
	for s.kept-s.sizes[0] >= maxPhaseLog {
		s.kept -= s.sizes[0]
		s.sizes = s.sizes[1:]
		s.keepFrom++
	}
	s.unsaved = &LiveLogChunk{RunID: s.run, Stage: s.stage, Phase: s.phase, Seq: s.seq,
		Text: strings.ToValidUTF8(withoutStepMarker(string(s.pending[:end])), "\uFFFD"), KeepFrom: s.keepFrom}
	s.pending = append([]byte(nil), s.pending[end:]...)
}

// JoinLiveLog joins the chunks of one phase that follow the given number. It
// says so where output is missing. It also returns the last chunk's number.
func JoinLiveLog(chunks []LiveLogChunk, after int) (string, int) {
	var text strings.Builder
	for _, chunk := range chunks {
		if chunk.Seq != after+1 {
			text.WriteString(truncationNotice)
		}
		text.WriteString(chunk.Text)
		after = chunk.Seq
	}
	return text.String(), after
}

// AppendLog adds output to a phase's log, keeping the end of what is too long.
func AppendLog(log, text string) string {
	text = strings.TrimRight(text, "\r\n")
	if text == "" {
		return log
	}
	log += text + "\n"
	if len(log) > maxPhaseLog {
		tail := log[len(log)-maxPhaseLog+len(truncationNotice):]
		log = truncationNotice + strings.ToValidUTF8(tail, "")
	}
	return log
}

// buildImage builds an image and records its output, which can be read while
// the build runs.
func (s *Service) buildImage(ctx context.Context, docker ImageBuilder, contextDir, dockerfile, image string, labels map[string]string, args imageargs.Settings, stageRun *StageRun) error {
	const phase = "container_setup"
	live := s.LiveLogs.open(stageRun.RunID, stageRun.Name, phase)
	defer live.close()
	stageRun.appendLog(phase, args.String())
	_, _ = io.WriteString(live, args.String())
	s.progress().ImageBuilding(image)
	shown := outputLines(s.progress())
	output, err := docker.Build(ctx, contextDir, dockerfile, image, labels, args.All(), io.MultiWriter(live, shown))
	shown.close()
	stageRun.appendLog(phase, output)
	return err
}
