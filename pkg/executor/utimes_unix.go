//go:build linux || darwin

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package executor

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// restoreSymlinkTimes sets the timestamps of the symlink p itself.
func restoreSymlinkTimes(p string, t time.Time) {
	ts := unix.NsecToTimespec(t.UnixNano())
	_ = unix.UtimesNanoAt(unix.AT_FDCWD, p, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

// isReadOnlyFS reports whether p resides on a read-only filesystem mount (EROFS).
func isReadOnlyFS(p string) bool {
	return errors.Is(unix.Access(p, unix.W_OK), unix.EROFS)
}

// withDirLock acquires an advisory flock on <dir>/.imgbuild.lock (shared or exclusive)
// while running fn so concurrent pods sharing an RWX cache PVC never corrupt blobs.
func withDirLock(dir string, exclusive bool, fn func() error) error {
	if err := os.MkdirAll(dir, defaultDirPerm); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".imgbuild.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	if err := unix.Flock(int(f.Fd()), how); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()
	return fn()
}
