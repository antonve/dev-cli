//go:build !linux

package syncer

// Platforms without inotify keep polling on every tick.
type sourceWatch struct{}

func (*sourceWatch) close()                 {}
func (*sourceWatch) start(string, []string) {}
func (*sourceWatch) quiet() bool            { return false }
