// Package safefile reads files that sit in folders other software (or other
// people) can write to, without trusting what a directory entry points at.
package safefile

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrNotRegular reports a directory entry that is not a plain file: a symbolic
// link, device, FIFO, socket or directory.
var ErrNotRegular = errors.New("not a regular file")

// ErrTooLarge reports a file larger than the caller's limit.
var ErrTooLarge = errors.New("file exceeds size limit")

// ReadRegular returns the contents of path only if it names a regular file of
// at most limit bytes. It never follows a symbolic link in the final path
// element, so a link planted where a sidecar is expected cannot make the
// server disclose another file, block on a FIFO, or read a device without
// end; and it never reads more than limit bytes, so an oversized file cannot
// exhaust memory. A missing file reports an error matching os.ErrNotExist.
func ReadRegular(path string, limit int64) ([]byte, os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	if before.Size() > limit {
		return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrTooLarge, path, before.Size(), limit)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	// The entry may have been swapped between Lstat and Open: require the
	// opened file to be the one that was inspected.
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("%w: %s (limit %d)", ErrTooLarge, path, limit)
	}
	return data, info, nil
}

// ReadRegularInRoot returns the contents of rel beneath root only if it names
// a regular file of at most limit bytes without escaping root via any
// intermediate or final symbolic link.
func ReadRegularInRoot(root *os.Root, rel string, limit int64) ([]byte, os.FileInfo, error) {
	f, info, err := openRegularInRoot(root, rel, limit)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("%w: %s (limit %d)", ErrTooLarge, rel, limit)
	}
	return data, info, nil
}

// OpenRegularInRoot opens rel beneath the directory rootPath only if it names
// a regular file that is reached without leaving rootPath through any
// symbolic link, and is not itself a symbolic link. A photo swapped for a link
// after it was indexed therefore cannot make the server stream a file from
// outside the library folder.
func OpenRegularInRoot(rootPath, rel string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	return openRegularInRoot(root, rel, -1)
}

// OpenRegularInOSRoot opens rel beneath an already-opened os.Root only if it
// names a regular file of at most limit bytes (when limit >= 0) without
// escaping root through any symbolic link.
func OpenRegularInOSRoot(root *os.Root, rel string, limit int64) (*os.File, os.FileInfo, error) {
	return openRegularInRoot(root, rel, limit)
}

// openRegularInRoot opens rel beneath root, requiring the opened file to be
// the regular file Lstat saw (no swap in between). A negative limit means
// no size limit.
func openRegularInRoot(root *os.Root, rel string, limit int64) (*os.File, os.FileInfo, error) {
	before, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}
	if limit >= 0 && before.Size() > limit {
		return nil, nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrTooLarge, rel, before.Size(), limit)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, rel)
	}
	return f, info, nil
}
