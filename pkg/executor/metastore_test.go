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
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type tarSpecEntry struct {
	name     string
	typeflag byte
	body     string
	mode     int64
	hasMode  bool
	uid      int
	gid      int
	linkname string
}

func makeTarStream(t *testing.T, entries []tarSpecEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Unix(1700000000, 0).UTC()
	for _, e := range entries {
		typ := e.typeflag
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if !e.hasMode && mode == 0 {
			if typ == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: typ,
			Mode:     mode,
			Uid:      e.uid,
			Gid:      e.gid,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
			ModTime:  now,
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%s): %v", e.name, err)
		}
		if len(e.body) > 0 {
			if _, err := io.WriteString(tw, e.body); err != nil {
				t.Fatalf("Write(%s): %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close tar writer: %v", err)
	}
	return buf.Bytes()
}

func readTarEntries(t *testing.T, r io.Reader) map[string]tarSpecEntry {
	t.Helper()
	out := make(map[string]tarSpecEntry)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("read tar entry: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar body %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = tarSpecEntry{
			name:     hdr.Name,
			typeflag: hdr.Typeflag,
			body:     string(data),
			mode:     hdr.Mode,
			uid:      hdr.Uid,
			gid:      hdr.Gid,
			linkname: hdr.Linkname,
		}
	}
}

func TestCleanTarPathRejectsTraversal(t *testing.T) {
	tests := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "", want: ""},
		{raw: ".", want: ""},
		{raw: "./", want: ""},
		{raw: "/", want: ""},
		{raw: "./etc/passwd", want: "etc/passwd"},
		{raw: "/usr/bin/app", want: "usr/bin/app"},
		{raw: "a/b/../c", want: "a/c"},
		{raw: "../etc/passwd", wantErr: true},
		{raw: "../../secret", wantErr: true},
		{raw: "/../../etc/shadow", wantErr: true},
		{raw: "foo/../../bar", wantErr: true},
	}
	for _, tc := range tests {
		got, err := CleanTarPath(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("CleanTarPath(%q) err=%v wantErr=%v", tc.raw, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("CleanTarPath(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestUnpackLayerWhiteoutsAndNonRootMetaStore(t *testing.T) {
	rootfs := filepath.Join(t.TempDir(), "rootfs")
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		t.Fatal(err)
	}
	ms := NewMetaStore()

	layer1 := makeTarStream(t, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir, mode: 0o555, uid: 0, gid: 0},
		{name: "etc/shadow", body: "root:*:0:0:::\n", mode: 0o000, hasMode: true, uid: 0, gid: 42},
		{name: "etc/keep.txt", body: "keep", mode: 0o444, uid: 0, gid: 0},
		{name: "etc/drop.txt", body: "drop", mode: 0o644, uid: 0, gid: 0},
		{name: "usr/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "usr/bin/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "usr/bin/su", body: "su-bin", mode: 0o4755, uid: 0, gid: 0},
		{name: "usr/bin/sh", typeflag: tar.TypeLink, linkname: "usr/bin/su", mode: 0o755},
		{name: "bin", typeflag: tar.TypeSymlink, linkname: "/usr/bin"},
		{name: "dev/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "dev/null", typeflag: tar.TypeChar, mode: 0o666},
		{name: "opt/old/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "opt/old/a.txt", body: "old-a", mode: 0o644},
		{name: "opt/old/b.txt", body: "old-b", mode: 0o644},
	})
	if err := UnpackLayerTar(bytes.NewReader(layer1), rootfs, ms); err != nil {
		t.Fatalf("unpack layer1: %v", err)
	}

	// Verify symlink containment on /bin -> /usr/bin inside rootfs + whiteouts.
	layer2 := makeTarStream(t, []tarSpecEntry{
		{name: "etc/.wh.drop.txt", mode: 0o644},
		{name: "opt/old/.wh..wh..opq", mode: 0o644},
		{name: "opt/old/new.txt", body: "new-only", mode: 0o644},
		{name: "bin/extra", body: "via-symlink", mode: 0o755},
	})
	if err := UnpackLayerTar(bytes.NewReader(layer2), rootfs, ms); err != nil {
		t.Fatalf("unpack layer2: %v", err)
	}

	// Non-root disk permissions must permit UID 1000 read/write/traverse.
	shadowInfo, err := os.Stat(filepath.Join(rootfs, "etc/shadow"))
	if err != nil {
		t.Fatalf("stat shadow: %v", err)
	}
	if shadowInfo.Mode().Perm()&0o600 != 0o600 {
		t.Errorf("expected 0600 on disk for shadow, got %o", shadowInfo.Mode().Perm())
	}
	etcInfo, err := os.Stat(filepath.Join(rootfs, "etc"))
	if err != nil {
		t.Fatalf("stat etc: %v", err)
	}
	if etcInfo.Mode().Perm()&0o700 != 0o700 {
		t.Errorf("expected 0700 on disk for etc, got %o", etcInfo.Mode().Perm())
	}

	// MetaStore preserves original UID/GID/setuid/mode bits.
	shadowMeta, ok := ms.Get("etc/shadow")
	if !ok || shadowMeta.GID != 42 || shadowMeta.Mode != 0o000 {
		t.Errorf("unexpected shadow meta: %+v (ok=%v)", shadowMeta, ok)
	}
	suMeta, ok := ms.Get("usr/bin/su")
	if !ok || suMeta.Mode != 0o4755 {
		t.Errorf("expected setuid 04755 in MetaStore, got %+v (ok=%v)", suMeta, ok)
	}

	// Whiteouts deleted files from both disk and MetaStore.
	if _, err := os.Stat(filepath.Join(rootfs, "etc/drop.txt")); !os.IsNotExist(err) {
		t.Errorf("expected etc/drop.txt to be removed by whiteout, err=%v", err)
	}
	if _, ok := ms.Get("etc/drop.txt"); ok {
		t.Errorf("expected etc/drop.txt deleted from MetaStore")
	}
	if _, err := os.Stat(filepath.Join(rootfs, "opt/old/a.txt")); !os.IsNotExist(err) {
		t.Errorf("expected opt/old/a.txt removed by opaque whiteout")
	}
	if _, ok := ms.Get("opt/old/a.txt"); ok {
		t.Errorf("expected opt/old/a.txt deleted from MetaStore")
	}
	data, err := os.ReadFile(filepath.Join(rootfs, "opt/old/new.txt"))
	if err != nil || string(data) != "new-only" {
		t.Errorf("expected opt/old/new.txt intact, got %q err=%v", string(data), err)
	}

	// /bin -> /usr/bin resolved inside rootfs to usr/bin/extra.
	extraData, err := os.ReadFile(filepath.Join(rootfs, "usr/bin/extra"))
	if err != nil || string(extraData) != "via-symlink" {
		t.Errorf("expected usr/bin/extra from symlinked /bin, got %q err=%v", string(extraData), err)
	}
}

func TestUnpackLayerRejectsPathTraversal(t *testing.T) {
	rootfs := filepath.Join(t.TempDir(), "rootfs")
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		t.Fatal(err)
	}
	badTar := makeTarStream(t, []tarSpecEntry{
		{name: "../../escape.txt", body: "pwned", mode: 0o644},
	})
	if err := UnpackLayerTar(bytes.NewReader(badTar), rootfs, NewMetaStore()); err == nil {
		t.Fatalf("expected error for tar path traversal, got nil")
	}
}

func TestBuildDiffLayerAndWhiteoutDedup(t *testing.T) {
	tmp := t.TempDir()
	rootfs := filepath.Join(tmp, "rootfs")
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		t.Fatal(err)
	}
	ms := NewMetaStore()
	baseTar := makeTarStream(t, []tarSpecEntry{
		{name: "etc/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "etc/resolv.conf", body: "nameserver 1.1.1.1\n", mode: 0o644},
		{name: "etc/config.txt", body: "v1", mode: 0o444},
		{name: "var/cache/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "var/cache/pkg/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "var/cache/pkg/idx", body: "123", mode: 0o644},
		{name: "proc/", typeflag: tar.TypeDir, mode: 0o555},
	})
	if err := UnpackLayerTar(bytes.NewReader(baseTar), rootfs, ms); err != nil {
		t.Fatal(err)
	}

	preSnap, err := TakeSnapshot(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := preSnap["proc"]; ok {
		t.Fatalf("expected /proc excluded from snapshot")
	}

	// Modify etc/config.txt without changing mode, add a new file, remove var/cache/pkg tree.
	if err := os.WriteFile(filepath.Join(rootfs, "etc/config.txt"), []byte("v2-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "etc/added.txt"), []byte("hello"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(rootfs, "var/cache/pkg")); err != nil {
		t.Fatal(err)
	}
	// Create a file under /proc to verify it's ignored by diff.
	if err := os.WriteFile(filepath.Join(rootfs, "proc/fake"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	postSnap, err := TakeSnapshot(rootfs)
	if err != nil {
		t.Fatal(err)
	}

	outTar := filepath.Join(tmp, "diff.tar")
	hasChanges, err := BuildDiffLayer(
		rootfs, preSnap, postSnap, ms, 0, 0,
		map[string]bool{"etc/resolv.conf": true}, outTar,
	)
	if err != nil {
		t.Fatalf("BuildDiffLayer: %v", err)
	}
	if !hasChanges {
		t.Fatalf("expected diff layer to have changes")
	}

	f, err := os.Open(outTar)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	entries := readTarEntries(t, f)

	if _, ok := entries["etc/resolv.conf"]; ok {
		t.Errorf("unchanged etc/resolv.conf should not appear in diff")
	}
	if _, ok := entries["proc/fake"]; ok {
		t.Errorf("/proc entries should not appear in diff")
	}
	cfgEntry, ok := entries["etc/config.txt"]
	if !ok || cfgEntry.mode != 0o444 || cfgEntry.body != "v2-longer" {
		t.Errorf("expected etc/config.txt to retain MetaStore mode 0444, got %+v (ok=%v)", cfgEntry, ok)
	}
	addedEntry, ok := entries["etc/added.txt"]
	if !ok || addedEntry.mode != 0o755 {
		t.Errorf("expected etc/added.txt mode 0755, got %+v (ok=%v)", addedEntry, ok)
	}
	if _, ok := entries["var/cache/.wh.pkg"]; !ok {
		t.Errorf("expected whiteout var/cache/.wh.pkg, got entries=%v", entries)
	}
	if _, ok := entries["var/cache/pkg/.wh.idx"]; ok {
		t.Errorf("did not expect redundant child whiteout under deleted dir")
	}
}

func TestResolveUserAndChown(t *testing.T) {
	rootfs := filepath.Join(t.TempDir(), "rootfs")
	if err := os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	passwdData := "root:x:0:0:root:/root:/bin/sh\napp:x:1001:1002:app:/home/app:/bin/sh\n"
	groupData := "root:x:0:\nstaff:x:2000:\n"
	if err := os.WriteFile(filepath.Join(rootfs, "etc/passwd"), []byte(passwdData), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "etc/group"), []byte(groupData), 0o644); err != nil {
		t.Fatal(err)
	}

	uid, gid, home, err := ResolveUser("app", rootfs)
	if err != nil || uid != 1001 || gid != 1002 || home != "/home/app" {
		t.Errorf("ResolveUser(app) = (%d,%d,%q,%v)", uid, gid, home, err)
	}
	uid, gid, home, err = ResolveUser("app:staff", rootfs)
	if err != nil || uid != 1001 || gid != 2000 || home != "/home/app" {
		t.Errorf("ResolveUser(app:staff) = (%d,%d,%q,%v)", uid, gid, home, err)
	}
	uid, gid, _, err = ResolveUser("1000", rootfs)
	if err != nil || uid != 1000 || gid != 0 {
		t.Errorf("ResolveUser(1000) = (%d,%d,%v)", uid, gid, err)
	}
	uid, gid, err = ResolveChown("1000:1000", rootfs)
	if err != nil || uid != 1000 || gid != 1000 {
		t.Errorf("ResolveChown(1000:1000) = (%d,%d,%v)", uid, gid, err)
	}
	if _, _, _, err := ResolveUser("missing", rootfs); err == nil {
		t.Errorf("expected error for unknown user")
	}
}
