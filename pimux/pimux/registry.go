package pimux

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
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

// Most readers need no lock. If a legacy file needs upgrading, read
// it again under the writer lock before replacing it.
func loadRegistry() (map[string]workspace, error) {
	path, err := registryPath()
	if err != nil {
		return nil, err
	}
	saved, migrate, err := readRegistry(path)
	if err != nil || !migrate {
		return saved, err
	}
	err = changeRegistry(func(current map[string]workspace) {
		saved = current
	})
	return saved, err
}

func readRegistry(path string) (map[string]workspace, bool, error) {
	registry := make(map[string]workspace)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return registry, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var entries map[string]workspace
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	if entries == nil {
		return nil, false, fmt.Errorf("%s: expected a workspace registry, got null", path)
	}
	migrate := false
	for key, w := range entries {
		valid := validName.MatchString(w.Name)
		if w.Manual {
			valid = w.TmuxName != ""
		}
		id, local := strings.CutPrefix(key, "local:")
		if (key != w.Path && key != w.key() && !(local && validPiID.MatchString(id))) ||
			!filepath.IsAbs(w.Path) || !filepath.IsAbs(w.Main) || !valid ||
			(w.PiID != "" && !validPiID.MatchString(w.PiID)) {
			return nil, false, fmt.Errorf("%s: invalid workspace entry %q", path, key)
		}
		// Without a Pi ID only the managed checkout is known. Never pass
		// a legacy label or tmux identity to a sibling in that directory.
		if w.PiID == "" {
			if w.Manual {
				migrate = true
				continue
			}
			tree := w.treeOnly()
			migrate = migrate || tree != w
			w = tree
		}
		if prev, ok := registry[w.key()]; ok && prev != w {
			return nil, false, fmt.Errorf("%s: conflicting session %q", path, w.key())
		}
		migrate = migrate || key != w.key()
		registry[w.key()] = w
	}
	return registry, migrate, nil
}

// Readers need no lock, so the file is replaced atomically from a temporary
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
	for _, w := range add {
		if w.PiID == "" && w != w.treeOnly() {
			return errNoPiID
		}
		if w.PiID != "" && !validPiID.MatchString(w.PiID) {
			return fmt.Errorf("invalid Pi session ID: %q", w.PiID)
		}
	}
	return changeRegistry(func(registry map[string]workspace) {
		for _, w := range add {
			key := w.key()
			if before != nil && registry[key] != before[key] {
				continue
			}
			registry[key] = w
		}
		for _, key := range drop {
			if before == nil || registry[key] == before[key] {
				delete(registry, key)
			}
		}
	})
}

func forgetWorkspace(path string) error {
	return changeRegistry(func(registry map[string]workspace) {
		for key, w := range registry {
			if w.Path == path {
				delete(registry, key)
			}
		}
	})
}

// Removes only the exact saved manual session under the registry lock.
func forgetSession(target string, expected workspace, required bool) error {
	var err error
	if writeErr := changeRegistry(func(registry map[string]workspace) {
		saved, ok := registry[target]
		if !ok {
			if required {
				err = fmt.Errorf("not a known session: %s", target)
			}
			return
		}
		if !saved.Manual || saved.PiID != expected.PiID || (required && saved.Path != expected.Path) {
			err = fmt.Errorf("session has changed; select it again")
			return
		}
		delete(registry, target)
	}); writeErr != nil {
		return writeErr
	}
	return err
}

func changeRegistry(change func(map[string]workspace)) error {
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
	registry, migrate, err := readRegistry(path)
	if err != nil {
		return err
	}
	before := maps.Clone(registry)
	change(registry)
	// A registered Pi already keeps its checkout discoverable.
	for _, w := range registry {
		if w.PiID != "" && w.sameTree(registry[w.Path]) {
			delete(registry, w.Path)
		}
	}
	if !migrate && maps.Equal(before, registry) {
		return nil
	}
	return saveRegistry(registry)
}

// A manual directory need not be a Git worktree. A registered worktree
// must still be listed if Git could scan its repository.
func staleEntries(registry map[string]workspace, scanned, managed map[string]bool) []string {
	var stale []string
	for key, w := range registry {
		if _, err := os.Stat(w.Path); os.IsNotExist(err) || (!w.Manual && scanned[w.Main] && !managed[w.Path]) {
			stale = append(stale, key)
		}
	}
	return stale
}

// Session keys and older workspace-path pins live beside the registry.
// The dashboard alone reads and writes them.
func pinsPath() (string, error) {
	path, err := registryPath()
	return filepath.Join(filepath.Dir(path), "pins.json"), err
}

// Whether a pinned workspace has gone.
func missing(path string) bool {
	if !filepath.IsAbs(path) {
		return false // a session key, not a filesystem path
	}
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
