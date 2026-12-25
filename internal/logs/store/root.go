package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Heartbeat timing. A running app touches its instance's heartbeat file every
// HeartbeatEvery; an instance directory whose heartbeat is older than
// StaleAfter belongs to an app that is gone (it crashed) and is deleted.
const (
	HeartbeatEvery = 30 * time.Second
	StaleAfter     = 3 * time.Minute
	heartbeatFile  = "alive"
)

// DefaultBase returns <UserCacheDir>/kuberoot/logs.
func DefaultBase() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("line store: locate cache dir: %w", err)
	}
	return filepath.Join(dir, "kuberoot", "logs"), nil
}

// Root holds one app instance's stores, in a directory of its own under a
// base directory shared by every instance. Instances never touch each
// other's live stores.
type Root struct {
	dir  string
	n    atomic.Uint64
	stop chan struct{}
	once sync.Once
	done chan struct{}
}

// NewRoot creates this instance's directory under base, deleting what
// instances that are gone left behind.
func NewRoot(base string) (*Root, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("line store: %w", err)
	}
	removeStale(base, time.Now())
	id := make([]byte, 6)
	_, _ = rand.Read(id)
	dir := filepath.Join(base, hex.EncodeToString(id))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("line store: %w", err)
	}
	r := &Root{dir: dir, stop: make(chan struct{}), done: make(chan struct{})}
	if err := r.beat(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	go r.heartbeat()
	return r, nil
}

// Dir returns the instance's directory.
func (r *Root) Dir() string { return r.dir }

// Open creates a new store in the instance's directory.
func (r *Root) Open(opts Options) (*Store, error) {
	return Open(filepath.Join(r.dir, strconv.FormatUint(r.n.Add(1), 10)), opts)
}

// Close stops the heartbeat and deletes the instance's directory with every
// store in it. Stores still open must be closed first on Windows, where open
// files cannot be deleted.
func (r *Root) Close() error {
	r.once.Do(func() { close(r.stop) })
	<-r.done
	return os.RemoveAll(r.dir)
}

func (r *Root) beat() error {
	now := time.Now()
	p := filepath.Join(r.dir, heartbeatFile)
	if err := os.Chtimes(p, now, now); errors.Is(err, os.ErrNotExist) {
		return os.WriteFile(p, nil, 0o600)
	} else if err != nil {
		return fmt.Errorf("line store: heartbeat: %w", err)
	}
	return nil
}

func (r *Root) heartbeat() {
	defer close(r.done)
	t := time.NewTicker(HeartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			_ = r.beat()
		}
	}
}

// removeStale deletes instance directories under base whose heartbeat (or,
// without one, the directory itself) is older than StaleAfter.
func removeStale(base string, now time.Time) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(base, e.Name())
		if !e.IsDir() {
			continue
		}
		fi, err := os.Stat(filepath.Join(p, heartbeatFile))
		if err != nil {
			fi, err = os.Stat(p)
		}
		if err == nil && now.Sub(fi.ModTime()) > StaleAfter {
			_ = os.RemoveAll(p)
		}
	}
}
