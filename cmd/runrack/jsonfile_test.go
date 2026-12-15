package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/YoanWai/runrack/internal/collect"
	"github.com/YoanWai/runrack/internal/state"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func readSnapshot(t *testing.T, path string) (state.Snapshot, bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return state.Snapshot{}, false
	}
	var snap state.Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("%s holds half a snapshot: %v", path, err)
	}
	return snap, true
}

func waitForSnapshot(t *testing.T, path string, ok func(state.Snapshot) bool) state.Snapshot {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if snap, found := readSnapshot(t, path); found && ok(snap) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no matching snapshot in %s", path)
	return state.Snapshot{}
}

func at(seconds int) state.Snapshot {
	return state.Snapshot{Schema: state.Schema, TakenAt: time.Unix(int64(seconds), 0).UTC()}
}

func takenAt(seconds int) func(state.Snapshot) bool {
	return func(snap state.Snapshot) bool { return snap.TakenAt.Equal(time.Unix(int64(seconds), 0)) }
}

func TestSnapshotFileIsReplacedWholeAndGroupReadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runrack.json")
	for _, seconds := range []int{1, 2} {
		if err := writeSnapshotFile(path, at(seconds)); err != nil {
			t.Fatal(err)
		}
	}
	if snap, _ := readSnapshot(t, path); !takenAt(2)(snap) || snap.Schema != state.Schema {
		t.Fatalf("got %+v", snap)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != jsonFileMode {
		t.Fatalf("mode %v %v", info.Mode(), err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
	if err := writeSnapshotFile(filepath.Join(dir, "missing", "runrack.json"), at(3)); err == nil {
		t.Fatal("a missing directory must fail")
	}
}

func TestSnapshotsAreWrittenOnEveryTickAndErrorsAreRetried(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out", "runrack.json")
	snaps, ticks := make(chan state.Snapshot), make(chan time.Time)
	var stderr syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		writeSnapshots(ctx, snaps, ticks, path, &stderr)
		close(done)
	}()

	ticks <- time.Now()
	snaps <- at(1)
	ticks <- time.Now()
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(stderr.String(), "runrack.json") < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("each failed write must be logged, stderr %q", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := os.Mkdir(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	snaps <- at(2)
	ticks <- time.Now()
	waitForSnapshot(t, path, takenAt(2))

	snaps <- at(3)
	snaps <- at(4)
	if snap, _ := readSnapshot(t, path); !takenAt(2)(snap) {
		t.Fatalf("written before the tick: %+v", snap)
	}
	ticks <- time.Now()
	waitForSnapshot(t, path, takenAt(4))

	cancel()
	<-done
}

func TestFirstSnapshotIsWrittenWithoutWaitingForATick(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runrack.json")
	snaps := make(chan state.Snapshot)
	go writeSnapshots(t.Context(), snaps, nil, path, &syncBuffer{})
	snaps <- at(1)
	waitForSnapshot(t, path, takenAt(1))
}

func TestSnapshotsCarrySavedHistory(t *testing.T) {
	dir := t.TempDir()
	historyPath := filepath.Join(dir, "history.json")
	finished := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	saved := map[string]any{"schema": "runrack.history/v1", "recent": []state.Result{{
		Runner: "zenbook-acme-1", Conclusion: state.ConclusionSuccess, FinishedAt: finished,
		Job: state.Job{ID: "j1", Repo: "acme/widgets", Workflow: "CI", Name: "test"},
	}}}
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(historyPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	engine := collect.New(collect.Options{ProcRoot: dir, CgroupRoot: dir, ContainerGlob: "none", HistoryPath: historyPath})
	snaps := make(chan state.Snapshot, 1)
	go engine.Run(t.Context(), snaps)
	path := filepath.Join(dir, "runrack.json")
	go writeSnapshots(t.Context(), snaps, nil, path, &syncBuffer{})
	snap := waitForSnapshot(t, path, func(state.Snapshot) bool { return true })
	if len(snap.Recent) != 1 || snap.Recent[0].ID != "j1" || !snap.Recent[0].FinishedAt.Equal(finished) {
		t.Fatalf("recent %+v", snap.Recent)
	}
}

func TestJSONFileStopsCleanlyOnSIGTERM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runrack.json")
	var stderr syncBuffer
	exit := make(chan int)
	go func() {
		exit <- run([]string{"--demo", "--json-file", path, "--every", "10ms"}, &bytes.Buffer{}, &stderr)
	}()
	waitForSnapshot(t, path, func(state.Snapshot) bool { return true })
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 || stderr.String() != "" {
			t.Fatalf("exit %d, stderr %q", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no exit after SIGTERM")
	}
}

func TestJSONFileFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--json-file", "x.json", "--every", "0s"},
		{"--json-file", "x.json", "--json"},
		{"--json-file", "x.json", "--once"},
	} {
		if _, err := parseFlags(args, &bytes.Buffer{}); err == nil {
			t.Errorf("%v must be refused", args)
		}
	}
}
