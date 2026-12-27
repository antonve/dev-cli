package syncer

import (
	"path/filepath"
	"syscall"
)

// Watch directories so an editor replacing a file also wakes the scan.
// Events are only a hint: Git and the content hash still decide what to sync.
type sourceWatch struct {
	fd     int
	active bool
}

func (w *sourceWatch) close() {
	if w.active {
		syscall.Close(w.fd)
		w.active = false
	}
}

func (w *sourceWatch) start(root string, paths []string) {
	if len(paths) == 0 {
		return
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return
	}
	w.fd, w.active = fd, true
	const events = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVE | syscall.IN_MODIFY | syscall.IN_ATTRIB | syscall.IN_MOVE_SELF | syscall.IN_DELETE_SELF
	seen := make(map[string]bool)
	root = filepath.Clean(root)
	for _, path := range paths {
		for dir := filepath.Dir(path); !seen[dir]; dir = filepath.Dir(dir) {
			seen[dir] = true
			if _, err := syscall.InotifyAddWatch(fd, dir, events|syscall.IN_ONLYDIR); err != nil {
				w.close()
				return
			}
			if dir == root {
				break
			}
		}
	}
}

func (w *sourceWatch) quiet() bool {
	if !w.active {
		return false
	}
	// Any event (including overflow) or unexpected error requires a full scan.
	var buf [4096]byte
	_, err := syscall.Read(w.fd, buf[:])
	return err == syscall.EAGAIN
}
