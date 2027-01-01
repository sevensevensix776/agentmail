// Package atomicfile replaces a file so a reader sees the old bytes or the new
// bytes, never a partial write, even across a crash.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write puts data at path with mode perm. It writes a temp file in the same
// directory (so rename stays on one filesystem), fsyncs it, renames it over
// path, then fsyncs the directory so the rename itself survives power loss.
// The parent directory must exist. On any error the temp file is removed and
// the old file is untouched.
func Write(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	// CreateTemp makes 0600; set the mode the caller asked for before the file is visible.
	if err := tmp.Chmod(perm); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return syncDir(dir)
}

// WriteVerified is Write plus a read-back: it re-reads path and fails if the
// bytes differ from data. Use it where a silent bad write is costly.
func WriteVerified(path string, data []byte, perm os.FileMode) error {
	if err := Write(path, data, perm); err != nil {
		return err
	}
	back, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(back) != string(data) {
		return fmt.Errorf("%s: read-back differs from what was written", path)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Some filesystems refuse fsync on a directory; the rename already happened, so do not fail the write for that.
	_ = d.Sync()
	return nil
}

// WriteAll is Write for a path whose parent directory may not exist yet: it
// creates the parent (and any missing ancestors, mode 0o755) first.
func WriteAll(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return Write(path, data, perm)
}
