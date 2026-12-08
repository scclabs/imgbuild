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
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// writeTrackedLayer writes the layer of a non-RUN step from the paths the step
// recorded in the MetaStore, so its cost is O(changed paths) instead of a walk
// of the whole rootfs. Metadata comes from ms; types and content from Lstat.
// It writes nothing and returns false when no path exists any more.
func writeTrackedLayer(
	rootfs string,
	ms *MetaStore,
	paths []string,
	defaultUID, defaultGID int,
	w io.Writer,
) (bool, error) {
	items := make([]diffItem, 0, len(paths))
	for _, rel := range paths {
		if rel == "" || isKernelPseudoPath(rel) {
			continue
		}
		full := hostPath(rootfs, rel)
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("stat %q: %w", rel, err)
		}
		entry, ok := snapshotEntryFor(rel, full, info)
		if !ok {
			continue
		}
		meta, has := ms.Get(rel)
		if !has {
			meta = FileMeta{UID: defaultUID, GID: defaultGID, Mode: fullModeFromFS(info.Mode()), ModTime: info.ModTime()}
		}
		items = append(items, diffItem{relPath: rel, entry: entry, meta: meta})
	}
	if len(items) == 0 {
		return false, nil
	}
	if err := writeDiffTar(rootfs, items, w); err != nil {
		return false, err
	}
	return true, nil
}

// openRegularNoFollow opens p for reading only if it is a regular file. It
// never follows a final symlink and never blocks on a FIFO.
func openRegularNoFollow(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%q is not a regular file", p)
	}
	return f, nil
}

// fifoHeader is the tar header of a FIFO; it has no body.
func fifoHeader(name string, meta FileMeta) *tar.Header {
	return &tar.Header{
		Name:     name,
		Mode:     meta.Mode,
		Uid:      meta.UID,
		Gid:      meta.GID,
		ModTime:  meta.ModTime,
		Typeflag: tar.TypeFifo,
		Format:   tar.FormatPAX,
	}
}
