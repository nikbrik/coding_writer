//go:build darwin || linux

package workspace

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// secureReadFile walks every component with openat(2) and O_NOFOLLOW. A
// concurrent symlink swap therefore cannot redirect a project-tool read.
func secureReadFile(root, path string) ([]byte, error) {
	rootFD, err := openAbsoluteDirNoFollow(root)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	defer unix.Close(rootFD)

	parts := strings.Split(filepath.ToSlash(path), "/")
	dirFD := rootFD
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		fd, openErr := unix.Openat(dirFD, part, flags, 0)
		if dirFD != rootFD {
			_ = unix.Close(dirFD)
		}
		if openErr != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: openErr}
		}
		if i < len(parts)-1 {
			dirFD = fd
			continue
		}
		file := os.NewFile(uintptr(fd), path)
		if file == nil {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("open %s: invalid file descriptor", path)
		}
		defer file.Close()
		info, statErr := file.Stat()
		if statErr != nil {
			return nil, statErr
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("open %s: not a regular file", path)
		}
		return io.ReadAll(io.LimitReader(file, MaxFileBytes+1))
	}
	return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
}

// openAbsoluteDirNoFollow resolves every workspace-root component relative to
// an already opened parent. O_NOFOLLOW therefore covers ancestors as well as
// the root leaf if a directory is swapped after Workspace.Open.
func openAbsoluteDirNoFollow(path string) (int, error) {
	if !filepath.IsAbs(path) {
		return -1, fmt.Errorf("workspace root must be absolute")
	}
	current, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, err
	}
	clean := filepath.Clean(path)
	if clean == "/" {
		return current, nil
	}
	for _, part := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			_ = unix.Close(current)
			return -1, fmt.Errorf("unsafe workspace root component")
		}
		next, openErr := unix.Openat(current, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if openErr != nil {
			return -1, openErr
		}
		current = next
	}
	return current, nil
}
