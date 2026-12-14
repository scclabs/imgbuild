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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

type passwdEntry struct {
	name string
	uid  int
	gid  int
	home string
}

// ResolveUser resolves a Dockerfile USER spec (e.g. "1000", "1000:1000", "nobody",
// "app:app") against <rootfs>/etc/passwd and <rootfs>/etc/group.
func ResolveUser(spec, rootfs string) (uid, gid int, home string, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" || trimmed == "0" || trimmed == "root" || trimmed == "0:0" || trimmed == "root:root" {
		return 0, 0, "/root", nil
	}
	passwdByName, passwdByUID := readPasswdFromRootfs(rootfs)
	groupByName := readGroupFromRootfs(rootfs)
	return resolveUserMaps(trimmed, passwdByName, passwdByUID, groupByName, false)
}

// ResolveChown resolves a COPY/ADD --chown spec against <rootfs>/etc/passwd and <rootfs>/etc/group.
func ResolveChown(spec, rootfs string) (uid, gid int, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, nil
	}
	passwdByName, passwdByUID := readPasswdFromRootfs(rootfs)
	groupByName := readGroupFromRootfs(rootfs)
	u, g, _, err := resolveUserMaps(trimmed, passwdByName, passwdByUID, groupByName, true)
	return u, g, err
}

// ResolveChownFromImage resolves a COPY/ADD --chown spec by reading numeric IDs directly
// or scanning etc/passwd and etc/group from baseImg layers when symbolic names are used.
func ResolveChownFromImage(spec string, baseImg v1.Image) (uid, gid int, err error) {
	return resolveChownFromImageBounded(spec, baseImg, DefaultLimits())
}

func resolveChownFromImageBounded(spec string, baseImg v1.Image, lim Limits) (uid, gid int, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, nil
	}
	userPart, groupPart, hasGroup := strings.Cut(trimmed, ":")
	uNum, uErr := strconv.Atoi(userPart)
	if uErr == nil && (!hasGroup || groupPart == "") {
		return uNum, uNum, nil
	}
	if uErr == nil && hasGroup {
		if gNum, gErr := strconv.Atoi(groupPart); gErr == nil {
			return uNum, gNum, nil
		}
	}

	files, err := readImageFiles(baseImg, lim, "etc/passwd", "etc/group")
	if err != nil {
		return 0, 0, err
	}
	var passwdByName map[string]passwdEntry
	var passwdByUID map[int]passwdEntry
	var groupByName map[string]int
	if data, ok := files["etc/passwd"]; ok {
		passwdByName, passwdByUID = parsePasswd(bytes.NewReader(data))
	}
	if data, ok := files["etc/group"]; ok {
		groupByName = parseGroup(bytes.NewReader(data))
	}
	u, g, _, err := resolveUserMaps(trimmed, passwdByName, passwdByUID, groupByName, true)
	return u, g, err
}

func resolveUserMaps(
	spec string,
	passwdByName map[string]passwdEntry,
	passwdByUID map[int]passwdEntry,
	groupByName map[string]int,
	defaultGIDMatchesUID bool,
) (uid, gid int, home string, err error) {
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	if userPart == "" {
		return 0, 0, "", fmt.Errorf("empty user in spec %q", spec)
	}

	if parsedUID, nerr := strconv.Atoi(userPart); nerr == nil {
		uid = parsedUID
		if entry, ok := passwdByUID[uid]; ok {
			gid = entry.gid
			home = entry.home
		} else if defaultGIDMatchesUID {
			gid = uid
		}
	} else {
		entry, ok := passwdByName[userPart]
		if !ok {
			return 0, 0, "", fmt.Errorf("unknown user %q in /etc/passwd", userPart)
		}
		uid = entry.uid
		gid = entry.gid
		home = entry.home
	}

	if hasGroup && groupPart != "" {
		if parsedGID, nerr := strconv.Atoi(groupPart); nerr == nil {
			gid = parsedGID
		} else if resolvedGID, ok := groupByName[groupPart]; ok {
			gid = resolvedGID
		} else {
			return 0, 0, "", fmt.Errorf("unknown group %q in /etc/group", groupPart)
		}
	}
	if home == "" {
		if uid == 0 {
			home = "/root"
		} else {
			home = "/"
		}
	}
	return uid, gid, home, nil
}

const maxPasswdFileBytes = 4 * 1024 * 1024

func readPasswdFromRootfs(rootfs string) (map[string]passwdEntry, map[int]passwdEntry) {
	if rootfs == "" {
		return nil, nil
	}
	_, hostPath, err := ResolveInRootfs(rootfs, "etc/passwd", true)
	if err != nil {
		return nil, nil
	}
	// openRegularNoFollow prevents blocking on a crafted FIFO placed at /etc/passwd.
	f, err := openRegularNoFollow(hostPath)
	if err != nil {
		return nil, nil
	}
	defer func() { _ = f.Close() }()
	return parsePasswd(io.LimitReader(f, maxPasswdFileBytes))
}

func readGroupFromRootfs(rootfs string) map[string]int {
	if rootfs == "" {
		return nil
	}
	_, hostPath, err := ResolveInRootfs(rootfs, "etc/group", true)
	if err != nil {
		return nil
	}
	f, err := openRegularNoFollow(hostPath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	return parseGroup(io.LimitReader(f, maxPasswdFileBytes))
}

func parsePasswd(r io.Reader) (map[string]passwdEntry, map[int]passwdEntry) {
	byName := make(map[string]passwdEntry)
	byUID := make(map[int]passwdEntry)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 {
			continue
		}
		uid, uerr := strconv.Atoi(fields[2])
		gid, gerr := strconv.Atoi(fields[3])
		if uerr != nil || gerr != nil {
			continue
		}
		home := "/"
		if len(fields) >= 6 && fields[5] != "" {
			home = fields[5]
		}
		entry := passwdEntry{name: fields[0], uid: uid, gid: gid, home: home}
		byName[entry.name] = entry
		if _, exists := byUID[uid]; !exists {
			byUID[uid] = entry
		}
	}
	return byName, byUID
}

func parseGroup(r io.Reader) map[string]int {
	byName := make(map[string]int)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 3 {
			continue
		}
		gid, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		byName[fields[0]] = gid
	}
	return byName
}

// readImageFiles scans layers top-down bounded by lim to retrieve final contents of specific paths without full unpack.
func readImageFiles(img v1.Image, lim Limits, targets ...string) (map[string][]byte, error) {
	lim = lim.withDefaults()
	want := make(map[string]bool, len(targets))
	for _, t := range targets {
		want[normalizeMetaKey(t)] = true
	}
	result := make(map[string][]byte, len(targets))
	deleted := make(map[string]bool)

	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	for i := len(layers) - 1; i >= 0 && len(result)+len(deleted) < len(want); i-- {
		rc, err := layers[i].Uncompressed()
		if err != nil {
			return nil, err
		}
		err = scanLayerForTargets(rc, lim, want, result, deleted)
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func scanLayerForTargets(
	r io.Reader,
	lim Limits,
	want map[string]bool,
	result map[string][]byte,
	deleted map[string]bool,
) error {
	lim = lim.withDefaults()
	const tarHeaderOverheadPerEntry = 1024
	streamLimit := max(lim.MaxLayerBytes+int64(lim.MaxLayerEntries)*tarHeaderOverheadPerEntry, lim.MaxLayerBytes)
	lr := &io.LimitedReader{R: r, N: streamLimit + 1}

	tr := tar.NewReader(lr)
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if lr.N <= 0 {
			return fmt.Errorf("%w: base layer stream exceeds %d bytes", ErrLimitExceeded, lim.MaxLayerBytes)
		}
		entries++
		if entries > lim.MaxLayerEntries {
			return fmt.Errorf("%w: base layer exceeds %d entries", ErrLimitExceeded, lim.MaxLayerEntries)
		}
		cleanRel, err := CleanTarPath(hdr.Name)
		if err != nil || cleanRel == "" {
			continue
		}
		base := path.Base(cleanRel)
		parent := path.Dir(cleanRel)
		if base == opaqueWhiteout {
			markPrefixDeleted(parent, want, result, deleted)
			continue
		}
		if targetRel, ok := strings.CutPrefix(base, whiteoutPrefix); ok {
			if parent != "." && parent != "" {
				targetRel = parent + "/" + targetRel
			}
			markPrefixDeleted(targetRel, want, result, deleted)
			continue
		}
		if !want[cleanRel] || deleted[cleanRel] {
			continue
		}
		if _, already := result[cleanRel]; already {
			continue
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0 {
			data, err := io.ReadAll(io.LimitReader(tr, maxPasswdFileBytes))
			if err != nil {
				return err
			}
			result[cleanRel] = data
		}
	}
}

func markPrefixDeleted(prefix string, want map[string]bool, result map[string][]byte, deleted map[string]bool) {
	norm := normalizeMetaKey(prefix)
	for k := range want {
		if _, found := result[k]; found {
			continue
		}
		if norm == "" || k == norm || strings.HasPrefix(k, norm+"/") {
			deleted[k] = true
		}
	}
}
