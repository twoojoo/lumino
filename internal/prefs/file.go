package prefs

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// WriteFileAtomic writes data with mode 0600 through a temporary file in the
// same directory and a rename, so a crash or a full disk never leaves a
// truncated file behind.
func WriteFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Quarantine moves an unreadable config file aside (path.broken-<time>) so
// the defaults that replace it can be saved without destroying it.
func Quarantine(path string, cause error) string {
	dst := fmt.Sprintf("%s.broken-%s", path, time.Now().Format("20060102-150405"))
	if err := os.Rename(path, dst); err != nil {
		return ""
	}
	return dst
}

// AppendLine adds a line to a file, after a newline when the last line misses
// it (cut by a crash, edited by hand).
func AppendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b := make([]byte, 0, len(line)+2)
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		var end [1]byte
		if _, err := f.ReadAt(end[:], st.Size()-1); err == nil && end[0] != '\n' {
			b = append(b, '\n')
		}
	}
	_, err = f.Write(append(append(b, line...), '\n'))
	return err
}
