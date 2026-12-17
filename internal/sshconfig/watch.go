package sshconfig

import (
	"context"
	"log/slog"
	"sync/atomic"

	"copilot-bridge/internal/watch"
)

// Store holds the current Config in an atomic pointer and can watch the
// ssh config file for changes, hot-reloading lock-free (same pattern as
// config.Store and workspaces.Store).
//
// Concurrency model: the watcher goroutine is the only writer and swaps
// the whole snapshot with an atomic store; every reader (the hook
// endpoint's host matcher) takes an atomic load. No mutex is used, and a
// failed reload keeps the previous snapshot.
type Store struct {
	path    string
	log     *slog.Logger
	current atomic.Pointer[Config]
}

// NewStore loads path once (best effort) and returns a Store. A missing or
// unreadable config is NOT fatal: the snapshot stays empty and Watch can
// still pick the file up once it appears. Call Watch to start
// hot-reloading in the background.
func NewStore(path string, log *slog.Logger) *Store {
	st := &Store{path: path, log: log}
	cfg, err := Load(path)
	if err != nil {
		log.Warn("ssh config: initial load failed", "path", path, "err", err)
		return st
	}
	st.current.Store(cfg)
	return st
}

// Load returns the current Config snapshot (atomic read, no lock). The
// returned pointer is immutable for the lifetime of the snapshot. It is
// nil when the initial load failed (and no reload has succeeded yet) —
// callers must handle the nil case.
func (st *Store) Load() *Config {
	return st.current.Load()
}

// Watch starts a background goroutine that watches the directory
// containing path for changes to the ssh config file and reloads the
// Store atomically. It returns immediately; the goroutine stops when ctx
// is cancelled.
func (st *Store) Watch(ctx context.Context) error {
	return watch.WatchFile(ctx, "ssh-config", st.path, watch.DefaultDebounce, st.reload, st.log)
}

// reload re-reads the file and atomically swaps the pointer. On error the
// previous Config is kept so a half-written file never blanks the host
// table.
func (st *Store) reload() {
	cfg, err := Load(st.path)
	if err != nil {
		st.log.Error("ssh config reload failed, keeping previous", "path", st.path, "err", err)
		return
	}
	st.current.Store(cfg)
	st.log.Info("ssh config reloaded", "path", st.path, "entries", len(cfg.Entries))
}
