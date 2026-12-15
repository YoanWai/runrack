package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/YoanWai/runrack/internal/state"
)

const jsonFileMode = 0o640

func runJSONFile(opts options, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	snaps := make(chan state.Snapshot, 1)
	if opts.demo {
		go playDemo(ctx, snaps)
	} else {
		if _, err := os.Stat("/proc/stat"); err != nil {
			fmt.Fprintln(stderr, "runrack: no /proc: runrack discovers runners on Linux only (try --demo)")
			return 1
		}
		engine, _ := newEngine(opts)
		go engine.Run(ctx, snaps)
	}
	ticker := time.NewTicker(opts.every)
	defer ticker.Stop()
	writeSnapshots(ctx, snaps, ticker.C, opts.jsonFile, stderr)
	return 0
}

// writeSnapshots writes the first snapshot as soon as it arrives, then the newest one on every tick, until ctx ends.
func writeSnapshots(ctx context.Context, snaps <-chan state.Snapshot, ticks <-chan time.Time, path string, stderr io.Writer) {
	var latest *state.Snapshot
	write := func() {
		if latest == nil {
			return
		}
		if err := writeSnapshotFile(path, *latest); err != nil {
			fmt.Fprintln(stderr, "runrack:", err)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case snap := <-snaps:
			first := latest == nil
			latest = &snap
			if first {
				write()
			}
		case <-ticks:
			write()
		}
	}
}

func encodeSnapshot(w io.Writer, snap state.Snapshot) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(snap)
}

// writeSnapshotFile replaces path in one rename, so a reader never sees half a snapshot.
func writeSnapshotFile(path string, snap state.Snapshot) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	err = errors.Join(encodeSnapshot(tmp, snap), tmp.Chmod(jsonFileMode), tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return nil
}
