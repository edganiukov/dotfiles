package pimux

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/edganiukov/pimux/pi"
)

func piDir() (string, error) {
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".pi", "agent"), nil
}

func syncPi() error {
	dir, err := piDir()
	if err != nil {
		return err
	}
	dest := filepath.Join(dir, "extensions", "pimux")
	if err := os.MkdirAll(filepath.Join(dest, "lib"), 0700); err != nil {
		return err
	}
	// Stage all changes first: a read or write error must not leave the
	// previous entrypoint importing libraries from a different version.
	type stagedFile struct{ temp, path string }
	var changes []stagedFile
	for _, name := range []string{"lib/notify.ts", "lib/tmux-agent-state.ts", "index.ts"} {
		data, err := pi.Files.ReadFile(name)
		if err != nil {
			return err
		}
		path := filepath.Join(dest, name)
		current, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if bytes.Equal(current, data) {
			continue
		}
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
		changes = append(changes, stagedFile{next.Name(), path})
	}
	// Publish the entrypoint last so Pi never discovers half a new install.
	for _, change := range changes {
		if err := os.Rename(change.temp, change.path); err != nil {
			return err
		}
	}
	return nil
}
