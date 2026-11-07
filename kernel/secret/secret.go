// Package secret reads and writes files that only the current user may access.
package secret

import (
	"fmt"
	"os"
	"path/filepath"
)

// Read returns a private file's contents. It refuses a file that other users can access,
// because a secret that may already have leaked shouldn't be trusted silently.
func Read(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be accessed by other users: run chmod 600 on it, or delete it to create a new one", path)
	}
	return os.ReadFile(path)
}

// Write saves a private file. It writes to a temporary file first, so a crash can't leave
// a partial secret under the real name.
func Write(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
