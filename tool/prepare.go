//go:build darwin || linux

package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"

	dist "github.com/StenHigh/spec-audit"
)

// prepareRun publishes the manifest only after the rest of the run is ready (§44.5).
// The caller holds the run lock. A retry may reuse a directory with host files.
func prepareRun(reports *os.Root, cfg Config, configPath, runID, sinceRun string) (TaskBatch, error) {
	if err := ensureRetention(cfg); err != nil {
		return TaskBatch{}, err
	}
	if _, err := reports.Lstat(runID + "/manifest.json"); err == nil || !os.IsNotExist(err) {
		return TaskBatch{}, errors.New("run уже существует; prepare не перезаписывает его")
	}
	m, err := snapshot(cfg)
	if err != nil {
		return TaskBatch{}, err
	}
	if len(m.Requirements) == 0 {
		return TaskBatch{}, errors.New("нет объявленных требований; это не доказательство отсутствия обязанностей")
	}
	scopeAdvisories(m)
	if sinceRun != "" {
		m.Incremental, err = incrementalPlan(reports, sinceRun, m)
		if err != nil {
			return TaskBatch{}, err
		}
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil || len(body)+1 > maxState {
		return TaskBatch{}, errors.New("manifest превышает 32 MiB")
	}
	state := newState(m)
	if err := checkStateSize(state); err != nil {
		return TaskBatch{}, err
	}
	if err := reports.MkdirAll(runID, 0700); err != nil {
		return TaskBatch{}, err
	}
	if err := noSymlinks(reports, runID); err != nil {
		return TaskBatch{}, err
	}
	run, err := reports.OpenRoot(runID)
	if err != nil {
		return TaskBatch{}, err
	}
	defer run.Close()
	journal, err := prepareToolVersion(run, "prepare", version)
	if err != nil {
		return TaskBatch{}, err
	}
	if err := writePreparedRun(reports, run, m, state, configPath, runID); err != nil {
		return TaskBatch{}, err
	}
	if err := atomicWrite(run, toolVersionsFile, journal, 0600); err != nil {
		return TaskBatch{}, err
	}
	if err := atomicWrite(run, "manifest.json", append(body, '\n'), 0400); err != nil {
		return TaskBatch{}, err
	}
	return taskBatch(cfg, runID, m, state), nil
}

func writePreparedRun(reports, run *os.Root, m Manifest, state State, configPath, runID string) error {
	if err := run.MkdirAll("results", 0700); err != nil {
		return err
	}
	if err := captureSources(reports, run, m); err != nil {
		return err
	}
	if err := saveState(run, state, nil); err != nil {
		return err
	}
	if err := run.MkdirAll("dispatch", 0700); err != nil {
		return err
	}
	if err := writeJSON(run, "dispatch/files.json", m.Files, 0600); err != nil {
		return err
	}
	// §61: the role reads one line per file without hashes.
	if err := atomicWrite(run, "dispatch/files.txt", filesListing(m.Files), 0600); err != nil {
		return err
	}
	protocol, err := fs.ReadFile(dist.Files, protocolPath)
	if err != nil {
		return err
	}
	if err := atomicWrite(run, "dispatch/protocol.txt", protocol, 0600); err != nil {
		return err
	}
	slog.Debug("dispatch: список файлов и протокол", "files", len(m.Files), "protocol_bytes", len(protocol))
	prompt, err := newDispatchPrompt(configPath, m.Config, runID)
	if err != nil {
		return err
	}
	for _, entry := range state.Entries {
		if err := writeDispatch(run, entry.Task, prompt, m.Incremental); err != nil {
			return err
		}
	}
	return nil
}

func taskBatch(cfg Config, runID string, m Manifest, state State) TaskBatch {
	batch := TaskBatch{RunID: runID, SnapshotID: m.SnapshotID, ProjectRoot: cfg.ProjectRoot, Runtime: cfg.Runtime, Tasks: pending(state), Files: m.Files, SDK: sdkRecordsFor(cfg.ReportsDir, runID, state.SDK), Incremental: incrementalSummary(m)}
	batch.Expected, batch.Submitted = len(state.Entries), len(state.Entries)-len(batch.Tasks)
	batch.DeliveryComplete, batch.PendingIDs = len(batch.Tasks) == 0, []string{}
	for _, task := range batch.Tasks {
		batch.PendingIDs = append(batch.PendingIDs, task.TaskID)
	}
	return batch
}
