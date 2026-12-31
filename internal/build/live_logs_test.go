package build

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/artifact"
	"app/internal/imageargs"
	"app/internal/packagestore"
)

type liveStore struct {
	saves [][]LiveLogChunk
	err   error
}

func (s *liveStore) SaveLiveLogs(_ context.Context, chunks []LiveLogChunk) error {
	s.saves = append(s.saves, chunks)
	return s.err
}

func (s *liveStore) text() string {
	var chunks []LiveLogChunk
	for _, save := range s.saves {
		chunks = append(chunks, save...)
	}
	text, _ := JoinLiveLog(chunks, 0)
	return text
}

// newTestLiveLogs saves only when told to.
func newTestLiveLogs(store LiveLogStore, report func(error)) *LiveLogs {
	logs := NewLiveLogs(store, report)
	logs.every = time.Hour
	return logs
}

func TestLiveLogsSaveAllStreamsTogetherInFullLines(t *testing.T) {
	store := &liveStore{}
	logs := newTestLiveLogs(store, nil)
	one, two := logs.open("run", "one", "p"), logs.open("run", "two", "p")
	streams := []*liveLog{one, two}
	one.Write([]byte("a\nb"))
	two.Write([]byte("c\n"))
	logs.save(streams, false)
	one.Write([]byte("b"))
	logs.save(streams, false)
	if len(store.saves) != 1 || len(store.saves[0]) != 2 || store.saves[0][0].Text != "a\n" {
		t.Fatalf("saves = %+v, want one with both streams, and none when nothing is new", store.saves)
	}
	one.Write([]byte("\n"))
	one.Write([]byte("end"))
	one.close()
	if last := store.saves[1][0]; last.Text != "bb\nend" || last.Seq != 2 {
		t.Fatalf("closing saved %+v", last)
	}
	one.Write([]byte("late\n"))
	if _, open := logs.streams[one]; open || len(store.saves) != 2 {
		t.Fatal("a closed stream is still saved")
	}
}

func TestALineTheCommandWaitsAtIsSaved(t *testing.T) {
	store := &liveStore{}
	logs := newTestLiveLogs(store, nil)
	stream := logs.open("run", "stage", "p")
	stream.Write([]byte("installing\nContinue? [y/N] "))
	for range 4 {
		logs.save([]*liveLog{stream}, false)
	}
	stream.Write([]byte("y\n"))
	stream.close()
	if len(store.saves) != 3 || store.saves[1][0].Text != "Continue? [y/N] " || store.text() != "installing\nContinue? [y/N] y\n" {
		t.Fatalf("saves = %+v", store.saves)
	}
}

func TestLiveLogsSaveAtTheirIntervalOnlyWhileOutputIsOpen(t *testing.T) {
	saved := make(chan string, 10)
	logs := NewLiveLogs(liveStoreFunc(func(chunks []LiveLogChunk) error { saved <- chunks[0].Text; return nil }), nil)
	logs.every = time.Millisecond
	stream := logs.open("run", "stage", "p")
	stream.Write([]byte("early\n"))
	select {
	case text := <-saved:
		if text != "early\n" {
			t.Fatalf("saved %q", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("output was not saved while the phase runs")
	}
	stream.close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		logs.mu.Lock()
		running := logs.running
		logs.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the goroutine outlives the streams")
		}
	}
}

type liveStoreFunc func([]LiveLogChunk) error

func (f liveStoreFunc) SaveLiveLogs(_ context.Context, chunks []LiveLogChunk) error { return f(chunks) }

func TestLiveLogsRetryTheSameChunkAndReportOnce(t *testing.T) {
	store := &liveStore{err: errors.New("locked")}
	reports := 0
	logs := newTestLiveLogs(store, func(error) { reports++ })
	stream := logs.open("run", "stage", "p")
	streams := []*liveLog{stream}
	stream.Write([]byte("a\n"))
	logs.save(streams, false)
	stream.Write([]byte("b\n"))
	logs.save(streams, false)
	store.err = nil
	logs.save(streams, false)
	logs.save(streams, false)
	if reports != 1 {
		t.Errorf("reported %d times, want once", reports)
	}
	// It may have been saved although it failed, so its text must not change.
	if store.saves[2][0].Text != "a\n" || store.saves[2][0].Seq != 1 || store.saves[3][0].Text != "b\n" {
		t.Fatalf("saves = %+v", store.saves)
	}
}

func TestAClosedLiveLogIsNotSavedAfterTheStage(t *testing.T) {
	store := &liveStore{err: errors.New("locked")}
	logs := newTestLiveLogs(store, nil)
	stream := logs.open("run", "stage", "p")
	stream.Write([]byte("a\n"))
	stream.close()
	store.err = nil
	// The interval may have listed the stream just before it was closed.
	logs.save([]*liveLog{stream}, false)
	if len(store.saves) != 1 {
		t.Fatalf("saves = %+v, want only the failed one", store.saves)
	}
}

func TestLiveLogsBoundWhatTheyKeep(t *testing.T) {
	store := &liveStore{}
	logs := newTestLiveLogs(store, nil)
	stream := logs.open("run", "stage", "p")
	line := strings.Repeat("x", 1023) + "\n"
	stream.Write([]byte("first\n" + strings.Repeat(line, 3<<10)))
	if len(stream.pending) > maxPhaseLog {
		t.Fatalf("%d bytes wait to be saved", len(stream.pending))
	}
	logs.save([]*liveLog{stream}, false)
	if text := store.text(); !strings.HasPrefix(text, truncationNotice+"xxx") {
		t.Fatalf("dropped output is not marked: %.60q", text)
	}
	for range 3 {
		stream.Write([]byte(strings.Repeat(line, 1<<10)))
		logs.save([]*liveLog{stream}, false)
	}
	if last := store.saves[3][0]; last.KeepFrom != last.Seq {
		t.Fatalf("chunk %d of 1 MiB keeps those from %d", last.Seq, last.KeepFrom)
	}
}

func TestLiveLogsSaveALongLineWithoutSplittingACharacter(t *testing.T) {
	store := &liveStore{}
	logs := newTestLiveLogs(store, nil)
	stream := logs.open("run", "stage", "p")
	text := strings.Repeat("x", maxPartialLine) + "é"
	stream.Write([]byte(text[:len(text)-1]))
	logs.save([]*liveLog{stream}, false)
	stream.Write([]byte(text[len(text)-1:]))
	stream.close()
	if len(store.saves) != 2 || store.text() != text {
		t.Fatalf("%d saves, joined %d bytes, want the %d written", len(store.saves), len(store.text()), len(text))
	}
}

func TestImageBuildOutputIsLiveAndRecordedOnce(t *testing.T) {
	store := &liveStore{}
	service := &Service{LiveLogs: newTestLiveLogs(store, nil)}
	stage := &StageRun{RunID: "run", Name: "build"}
	args := imageargs.Settings{Args: map[string]string{"X": "1"}}
	if err := service.buildImage(context.Background(), &fakeDocker{failBuild: true}, "", "", "image", nil, args, stage); err == nil {
		t.Fatal("the failure of the image build is lost")
	}
	if log := stage.Logs["container_setup"]; log != "Build argument X=1\nimage build output\n" || AppendLog("", store.text()) != log {
		t.Fatalf("recorded %q, live %q", log, store.text())
	}
	// Without live logs the result is the same.
	service.LiveLogs, stage.Logs = nil, nil
	if err := service.buildImage(context.Background(), &fakeDocker{}, "", "", "image", nil, args, stage); err != nil || stage.Logs["container_setup"] == "" {
		t.Fatalf("without live logs: %v, %v", stage.Logs, err)
	}
}

func TestStepOutputIsLiveAsItIsRecorded(t *testing.T) {
	for _, fail := range []string{"", "publish"} {
		live := &liveStore{}
		repo := Repository{ID: "git:1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
		workspace, store := t.TempDir(), &memoryStore{repo: repo}
		service := Service{
			Images: fakeImages{}, Workspace: workspace, Store: store, Docker: &fakeDocker{failStage: fail},
			Git:         &fakeGit{repo: repo, spec: credentialPipeline},
			Artifacts:   artifact.Local{Root: filepath.Join(workspace, "artifacts")},
			Packages:    packagestore.Local{Root: t.TempDir()},
			Credentials: &fakeCredentials{allowed: true},
			LiveLogs:    newTestLiveLogs(live, nil),
		}
		if _, err := service.Trigger(context.Background(), repo.URL, strings.Repeat("a", 40), "manual"); (err != nil) != (fail != "") {
			t.Fatal(err)
		}
		var steps []LiveLogChunk
		for _, save := range live.saves {
			for _, chunk := range save {
				if chunk.Phase == "stage_run" {
					steps = append(steps, chunk)
				}
			}
		}
		text, _ := JoinLiveLog(steps, 0)
		recorded := store.stages["publish"].Logs["stage_run"]
		if AppendLog("", text) != recorded || !strings.Contains(text, "$ publish\nusing ***") {
			t.Fatalf("live %q, recorded %q", text, recorded)
		}
	}
}
