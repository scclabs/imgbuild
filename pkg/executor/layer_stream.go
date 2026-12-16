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
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/klauspost/compress/zstd"
	"github.com/klauspost/pgzip"
)

// layerWriter streams an uncompressed layer tar once: the bytes are hashed for
// the DiffID, compressed with parallel gzip or zstd, hashed again for the digest,
// counted and written to a temp file in the OCI layout blob directory. Commit
// renames the file to its digest, so no layer is ever buffered in memory or
// stored uncompressed.
type layerWriter struct {
	blobDir string
	f       *os.File
	bw      *bufio.Writer
	comp    io.WriteCloser
	diff    hash.Hash
	digest  hash.Hash
	size    countingWriter
	w       io.Writer
	done    bool
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

func newLayerWriter(blobDir, compression string) (*layerWriter, error) {
	if err := os.MkdirAll(blobDir, defaultDirPerm); err != nil {
		return nil, fmt.Errorf("create blob dir %q: %w", blobDir, err)
	}
	f, err := os.CreateTemp(blobDir, ".layer-*")
	if err != nil {
		return nil, fmt.Errorf("create layer temp file: %w", err)
	}
	lw := &layerWriter{
		blobDir: blobDir,
		f:       f,
		diff:    sha256.New(),
		digest:  sha256.New(),
	}
	lw.bw = bufio.NewWriterSize(f, 1<<20)
	sink := io.MultiWriter(lw.bw, lw.digest, &lw.size)
	concurrency := min(max(runtime.GOMAXPROCS(0), 1), 8)
	if compression == LayerCompressionZstd {
		zw, zerr := zstd.NewWriter(sink,
			zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(concurrency),
		)
		if zerr != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return nil, zerr
		}
		lw.comp = zw
	} else {
		gz, gerr := pgzip.NewWriterLevel(sink, pgzip.BestSpeed)
		if gerr != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return nil, gerr
		}
		if serr := gz.SetConcurrency(256<<10, concurrency); serr != nil {
			_ = gz.Close()
			_ = f.Close()
			_ = os.Remove(f.Name())
			return nil, serr
		}
		lw.comp = gz
	}
	lw.w = io.MultiWriter(lw.diff, lw.comp)
	return lw, nil
}

// Write implements io.Writer for the uncompressed tar stream.
func (lw *layerWriter) Write(p []byte) (int, error) {
	return lw.w.Write(p)
}

// Commit finishes the stream and returns the layer backed by the blob file.
func (lw *layerWriter) Commit(mediaType types.MediaType) (*blobLayer, error) {
	if lw.done {
		return nil, fmt.Errorf("layer writer already finished")
	}
	lw.done = true
	err := lw.comp.Close()
	if err == nil {
		err = lw.bw.Flush()
	}
	if cerr := lw.f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(lw.f.Name())
		return nil, fmt.Errorf("finish layer blob: %w", err)
	}
	digest := v1.Hash{Algorithm: sha256Algorithm, Hex: hex.EncodeToString(lw.digest.Sum(nil))}
	final := filepath.Join(lw.blobDir, digest.Hex)
	if err := os.Rename(lw.f.Name(), final); err != nil {
		_ = os.Remove(lw.f.Name())
		return nil, fmt.Errorf("store layer blob %s: %w", digest, err)
	}
	return &blobLayer{
		path:      final,
		digest:    digest,
		diffID:    v1.Hash{Algorithm: sha256Algorithm, Hex: hex.EncodeToString(lw.diff.Sum(nil))},
		size:      lw.size.n,
		mediaType: mediaType,
	}, nil
}

// Abort discards the partial blob.
func (lw *layerWriter) Abort() {
	if lw.done {
		return
	}
	lw.done = true
	_ = lw.comp.Close()
	_ = lw.f.Close()
	_ = os.Remove(lw.f.Name())
}

// blobLayer is a gzip-compressed layer stored as a file.
type blobLayer struct {
	path      string
	open      func() (io.ReadCloser, error)
	digest    v1.Hash
	diffID    v1.Hash
	size      int64
	mediaType types.MediaType
}

var _ v1.Layer = (*blobLayer)(nil)

func (l *blobLayer) Digest() (v1.Hash, error)            { return l.digest, nil }
func (l *blobLayer) DiffID() (v1.Hash, error)            { return l.diffID, nil }
func (l *blobLayer) Size() (int64, error)                { return l.size, nil }
func (l *blobLayer) MediaType() (types.MediaType, error) { return l.mediaType, nil }

// Compressed returns the stored blob.
func (l *blobLayer) Compressed() (io.ReadCloser, error) {
	if l.open != nil {
		return l.open()
	}
	return os.Open(l.path)
}

// Uncompressed returns the layer tar, decompressing gzip or zstd blobs.
func (l *blobLayer) Uncompressed() (io.ReadCloser, error) {
	rc, err := l.Compressed()
	if err != nil {
		return nil, err
	}
	if !l.mediaType.IsLayer() || isUncompressedLayer(l.mediaType) {
		return rc, nil
	}
	br := bufio.NewReader(rc)
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = rc.Close()
		return nil, err
	}
	// Zstd magic: 28 B5 2F FD
	if len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd {
		dec, zerr := zstd.NewReader(br)
		if zerr != nil {
			_ = rc.Close()
			return nil, zerr
		}
		return &readCloser{Reader: dec, close: func() error {
			dec.Close()
			return rc.Close()
		}}, nil
	}
	// Gzip magic: 1F 8B
	if len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, gerr := pgzip.NewReader(br)
		if gerr != nil {
			_ = rc.Close()
			return nil, gerr
		}
		return &readCloser{Reader: gz, close: func() error {
			cerr := gz.Close()
			if rerr := rc.Close(); cerr == nil {
				cerr = rerr
			}
			return cerr
		}}, nil
	}
	return &readCloser{Reader: br, close: rc.Close}, nil
}

func isUncompressedLayer(mt types.MediaType) bool {
	return mt == types.OCIUncompressedLayer || mt == types.OCIUncompressedRestrictedLayer
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r *readCloser) Close() error { return r.close() }

// layerMediaType returns the layer media type matching the manifest format and
// configured compression algorithm.
func layerMediaType(img v1.Image, compression string) types.MediaType {
	if compression == LayerCompressionZstd {
		return types.OCILayerZStd
	}
	mt, err := img.MediaType()
	if err == nil && mt == types.OCIManifestSchema1 {
		return types.OCILayer
	}
	return types.DockerLayer
}
