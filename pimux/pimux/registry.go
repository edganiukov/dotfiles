package pimux

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// Last known session and workspace identities survive tmux restarts. Git
// still decides whether a worktree exists and whether it can be removed.
func registryPath() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "pimux", "sessions.json"), nil
}

// Keyed by worktree path. A missing file is an empty registry.
func loadRegistry() (map[string]workspace, error) {
	path, err := registryPath()
	if err != nil {
		return nil, err
	}
	registry := make(map[string]workspace)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return registry, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &registry); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if registry == nil {
		return nil, fmt.Errorf("%s: expected a workspace registry, got null", path)
	}
	for key, w := range registry {
		valid := validName.MatchString(w.Name)
		if w.Manual {
			valid = w.TmuxName != ""
		}
		if key != w.Path || !filepath.IsAbs(key) || !filepath.IsAbs(w.Main) || !valid {
			return nil, fmt.Errorf("%s: invalid workspace entry %q", path, key)
		}
	}
	return registry, nil
}

// Readers never lock, so the file is replaced atomically from a temporary
// file in the same directory.
func saveRegistry(registry map[string]workspace) error {
	path, err := registryPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(registry, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(data, '\n'))
}

func writeAtomic(path string, data []byte) error {
	next, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(next.Name())
	_, writeErr := next.Write(data)
	closeErr := next.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(next.Name(), path)
}

// The popup and the dashboard refresh every second and may run at once, so
// changes are read, applied and written under an exclusive lock on a sibling
// file.
// Nothing is written unless an entry actually changes.
func updateRegistry(add []workspace, drop []string) error {
	return reconcileRegistry(nil, add, drop)
}

// A background discovery must not undo a newer rename, stop or removal.
func reconcileRegistry(before map[string]workspace, add []workspace, drop []string) error {
	path, err := registryPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	registry, err := loadRegistry()
	if err != nil {
		return err
	}
	changed := false
	for _, w := range add {
		if registry[w.Path] != w && (before == nil || registry[w.Path] == before[w.Path]) {
			registry[w.Path] = w
			changed = true
		}
	}
	for _, path := range drop {
		if current, ok := registry[path]; ok && (before == nil || current == before[path]) {
			delete(registry, path)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return saveRegistry(registry)
}

// A manual directory need not be a Git worktree. A registered worktree
// must still be listed if Git could scan its repository.
func staleEntries(registry map[string]workspace, scanned, managed map[string]bool) []string {
	var stale []string
	for path, w := range registry {
		if _, err := os.Stat(path); os.IsNotExist(err) || (!w.Manual && scanned[w.Main] && !managed[path]) {
			stale = append(stale, path)
		}
	}
	return stale
}

// The dashboard's pinned sessions, by workspace path, beside the registry.
// The dashboard alone reads and writes them.
func pinsPath() (string, error) {
	path, err := registryPath()
	return filepath.Join(filepath.Dir(path), "pins.json"), err
}

// Whether a pinned workspace has gone.
func missing(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// A missing or unreadable file is no pins. Pins whose workspace has gone
// are left out.
func loadPins() map[string]bool {
	pins := make(map[string]bool)
	path, err := pinsPath()
	if err != nil {
		return pins
	}
	var paths []string
	if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &paths) == nil {
		for _, p := range paths {
			if !missing(p) {
				pins[p] = true
			}
		}
	}
	return pins
}

// Saves the pins whose workspace is still there, so that the file does not
// grow forever.
func savePins(pins map[string]bool) error {
	path, err := pinsPath()
	if err != nil {
		return err
	}
	paths := []string{}
	for p := range pins {
		if !missing(p) {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	data, err := json.MarshalIndent(paths, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}
