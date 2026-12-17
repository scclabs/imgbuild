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
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	archiveExtractTimeout = 10 * time.Second
	archiveFuzzLimitsMax  = int64(1 << 16)
)

func archiveFuzzLimits() Limits {
	return Limits{MaxFileBytes: archiveFuzzLimitsMax, MaxLayerBytes: 1 << 18, MaxLayerEntries: 256}
}

type zipSpecEntry struct {
	name string
	body string
	link string
}

func makeZipStream(t testing.TB, entries []zipSpecEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		body := e.body
		if e.link != "" {
			hdr.SetMode(os.ModeSymlink | 0o777)
			body = e.link
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// dirEntryMismatch reports whether dir holds exactly the named entries. It is the
// escape oracle for extraction fuzzing: anything an attacker archive manages to
// write outside the destination shows up here, whether it lands in a sibling
// directory or in the extraction parent.
func dirEntryMismatch(dir string, want ...string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(got)
	w := slices.Sorted(slices.Values(want))
	if !slices.Equal(got, w) {
		return fmt.Errorf("directory %q holds %v, want %v", dir, got, w)
	}
	return nil
}

// TestExtractionEscapeOracleIsSensitive proves the oracle used by the extraction
// fuzz targets and table tests is not vacuous.
func TestExtractionEscapeOracleIsSensitive(t *testing.T) {
	dir := t.TempDir()
	if err := dirEntryMismatch(dir, "dest"); err == nil {
		t.Fatal("oracle accepted an empty directory as holding the expected entries")
	}
	for _, d := range []string{"dest", "escaped"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := dirEntryMismatch(dir, "dest"); err == nil {
		t.Fatal("oracle did not notice a file written outside the destination")
	}
	if err := dirEntryMismatch(dir, "dest", "escaped"); err != nil {
		t.Fatalf("oracle rejected the actual directory contents: %v", err)
	}
}

// TestExtractArchiveRefusesEscapeShapes runs the known archive escape shapes that
// the fuzz corpus seeds carry, for both tar and zip containers and for strip 0/1.
func TestExtractArchiveRefusesEscapeShapes(t *testing.T) {
	seeds := map[string][]byte{
		"tar-relative-escape": makeTarStream(t, []tarSpecEntry{{name: "../escape", body: "x"}}),
		"tar-absolute":        makeTarStream(t, []tarSpecEntry{{name: "/abs", body: "x"}}),
		"tar-deep-escape":     makeTarStream(t, []tarSpecEntry{{name: "../../../escape", body: "x"}}),
		"tar-symlink-chain": makeTarStream(t, []tarSpecEntry{
			{name: "l", typeflag: tar.TypeSymlink, linkname: "../../.."},
			{name: "l/escape", body: "e"},
		}),
		"tar-hardlink-escape": makeTarStream(t, []tarSpecEntry{
			{name: "l", typeflag: tar.TypeLink, linkname: "../../escape"},
		}),
		"zip-relative-escape": makeZipStream(t, []zipSpecEntry{{name: "../escape", body: "x"}}),
		"zip-absolute":        makeZipStream(t, []zipSpecEntry{{name: "/abs", body: "x"}}),
		"zip-deep-escape":     makeZipStream(t, []zipSpecEntry{{name: "../../../escape", body: "x"}}),
		"zip-symlink-chain": makeZipStream(t, []zipSpecEntry{
			{name: "l", link: "../../.."},
			{name: "l/escape", body: "e"},
		}),
	}
	for name, data := range seeds {
		for _, strip := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/strip=%d", name, strip), func(t *testing.T) {
				base := t.TempDir()
				dest := filepath.Join(base, "dest")
				sibling := filepath.Join(base, "sibling")
				for _, d := range []string{dest, sibling} {
					if err := os.Mkdir(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				archivePath := filepath.Join(base, "archive.bin")
				if err := os.WriteFile(archivePath, data, 0o644); err != nil {
					t.Fatal(err)
				}
				err := extractArchiveFile(archivePath, dest, strip, archiveFuzzLimits())
				if err := dirEntryMismatch(base, "archive.bin", "dest", "sibling"); err != nil {
					t.Fatalf("extraction (err=%v) wrote outside %q: %v", err, dest, err)
				}
				inside, rerr := os.ReadDir(sibling)
				if rerr != nil {
					t.Fatal(rerr)
				}
				if len(inside) != 0 {
					t.Fatalf("extraction (err=%v) wrote into the sibling directory: %v", err, inside)
				}
			})
		}
	}
}

// extractArchiveFuzzCase runs one extraction into a fresh tree and asserts the
// oracle invariant: the parent directory may only hold the archive, the
// destination, and the sibling sentinel.
func extractArchiveFuzzCase(t *testing.T, data []byte, extract func(archivePath, dest string) error) {
	t.Helper()
	base := t.TempDir()
	dest := filepath.Join(base, "dest")
	sibling := filepath.Join(base, "sibling")
	for _, d := range []string{dest, sibling} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	archivePath := filepath.Join(base, "archive.bin")
	if err := os.WriteFile(archivePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = extract(archivePath, dest)
	}()
	select {
	case <-done:
	case <-time.After(archiveExtractTimeout):
		t.Fatalf("extraction hung on %d bytes: %x", len(data), truncateForLog(data))
	}
	if err := dirEntryMismatch(base, "archive.bin", "dest", "sibling"); err != nil {
		t.Fatalf("extraction wrote outside %q: %v", dest, err)
	}
	inside, err := os.ReadDir(sibling)
	if err != nil {
		t.Fatal(err)
	}
	if len(inside) != 0 {
		t.Fatalf("extraction wrote into a sibling directory: %v", inside)
	}
}

func truncateForLog(data []byte) []byte {
	if len(data) > 64 {
		return data[:64]
	}
	return data
}

// FuzzExtractArchive feeds arbitrary bytes to the tar/gzip/zip dispatcher used for
// COPY/ADD archives. The oracle is the extraction escape invariant plus the
// per-iteration timeout: any input that lands a file outside the destination, or
// that hangs the extractor, fails the run.
func FuzzExtractArchive(f *testing.F) {
	f.Add(makeTarStream(f, []tarSpecEntry{{name: "a/", typeflag: tar.TypeDir}, {name: "a/b", body: "x"}}))
	f.Add(makeTarStream(f, []tarSpecEntry{{name: "../escape", body: "x"}, {name: "/abs", body: "z"}}))
	f.Add(makeTarStream(f, []tarSpecEntry{
		{name: "l", typeflag: tar.TypeSymlink, linkname: "../../.."},
		{name: "l/escape", body: "e"},
	}))
	f.Add(makeZipStream(f, []zipSpecEntry{{name: "a/b", body: "x"}}))
	f.Add(makeZipStream(f, []zipSpecEntry{{name: "../escape", body: "x"}, {name: "l", link: "../../.."}}))
	f.Add([]byte("PK\x03\x04"))
	f.Add([]byte{0x1f, 0x8b, 0x08, 0x00})
	f.Add([]byte("not an archive"))
	f.Fuzz(func(t *testing.T, data []byte) {
		extractArchiveFuzzCase(t, data, func(archivePath, dest string) error {
			return extractArchiveFile(archivePath, dest, 1, archiveFuzzLimits())
		})
	})
}

// FuzzExtractZip feeds arbitrary bytes straight to the zip path, so the corpus
// does not depend on the PK magic dispatch of extractArchiveFile.
func FuzzExtractZip(f *testing.F) {
	f.Add(makeZipStream(f, []zipSpecEntry{{name: "a/b", body: "x"}}))
	f.Add(makeZipStream(f, []zipSpecEntry{
		{name: "../escape", body: "x"},
		{name: "l", link: "../../.."},
		{name: "sub/", body: ""},
	}))
	f.Add([]byte("PK\x05\x06"))
	f.Add([]byte("PK\x03\x04\x14\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		extractArchiveFuzzCase(t, data, func(archivePath, dest string) error {
			return extractZipFile(archivePath, dest, 1, archiveFuzzLimits())
		})
	})
}

// redactingWriterLeak reports whether emitted output discloses secret. It looks
// for the secret in each run of emitted text lying between redaction markers, and
// never across one, because the marker is what the writer emits where the secret
// was and nothing joins the two sides of it: with the secret "ab" and the input
// "aabb" the writer correctly emits `a[REDACTED]b`, and joining those flanks into
// "ab" would report the redaction itself as a leak. Occurrences of the secret
// inside the marker are likewise not disclosure for a short secret whose letters
// the marker happens to contain. Both are properties of the marker, so the check
// is about bytes the writer echoed through, which do appear inside a run.
//
// The one case this cannot see is a secret that itself contains redactionMarker:
// the writer's output for it is byte-for-byte what a correct redactor would emit,
// so no oracle over the output can tell the two apart.
func redactingWriterLeak(emitted, secret string) bool {
	for _, run := range strings.Split(emitted, redactionMarker) {
		if strings.Contains(run, secret) {
			return true
		}
	}
	return false
}

// TestRedactionLeakOracleIsSensitive guards the oracle the fuzz target relies on:
// it must reject output that carries the secret verbatim and accept every output
// that redacted the secret the writer is contracted to redact. Both counterexamples
// real fuzzing produced for weaker versions of this check are pinned here.
func TestRedactionLeakOracleIsSensitive(t *testing.T) {
	const secret = "s3cr3t-token"
	leaky := "fatal: could not read from https://user:" + secret + "@git.example/repo"
	if !redactingWriterLeak(leaky, secret) {
		t.Fatal("oracle accepted output that echoes the secret verbatim, so it cannot catch a real leak")
	}
	if redactingWriterLeak(strings.ReplaceAll(leaky, secret, redactionMarker), secret) {
		t.Fatal("oracle rejected output that redacted every occurrence of the secret")
	}
	if redactingWriterLeak("fatal: could not read from "+redactionMarker+"@git.example/repo", "E") {
		t.Fatal("oracle reported the redaction marker itself as a leak")
	}
	if redactingWriterLeak("a"+redactionMarker+"b", "ab") {
		t.Fatal("oracle reported redacted flanks of the secret as a leak")
	}
	if redactingWriterLeak("a"+redactionMarker+"b", "abz") {
		t.Fatal("oracle accepted text that was never emitted as a leak")
	}
}

// FuzzRedactingWriterSecrets asserts the invariant git credential redaction must
// hold for every input and every write chunking: flushed, the redacting writer
// never emits the secret as raw bytes. A leak here would print a credential into
// build logs.
func FuzzRedactingWriterSecrets(f *testing.F) {
	f.Add("token-abcdef", []byte("hello token-abcdef world"), byte(4))
	f.Add("s", []byte("ssss"), byte(1))
	f.Add("abc", []byte("xxabc"), byte(2))
	f.Add("abcab", []byte("abcabcab"), byte(3))
	// Both of these failed earlier, weaker versions of the oracle below, so they
	// stay as seeds: the fuzzer keeps reporting them if the check regresses.
	f.Add("E", []byte("E"), byte(0))
	f.Add("ab", []byte("aabb"), byte('d'))
	f.Fuzz(func(t *testing.T, secret string, data []byte, chunk uint8) {
		if secret == "" {
			t.Skip("an empty secret disables redaction by contract")
		}
		var out bytes.Buffer
		w := newRedactingWriter(&out, secret)
		step := int(chunk)%32 + 1
		for i := 0; i < len(data); i += step {
			end := min(i+step, len(data))
			if _, err := w.Write(data[i:end]); err != nil {
				t.Fatal(err)
			}
		}
		w.Flush()
		if redactingWriterLeak(out.String(), secret) {
			t.Fatalf("redacting writer leaked secret %q: emitted %q", secret, out.String())
		}
	})
}

// TestRedactSecretErrorKeepsSecretOutOfMessages pins the error-path redaction used
// for git failures, including errors that wrap the secret in other text.
func TestRedactSecretErrorKeepsSecretOutOfMessages(t *testing.T) {
	const secret = "s3cr3t-token"
	cases := []error{
		nil,
		fmt.Errorf("git failed: %s", secret),
		fmt.Errorf("wrapped: %w", fmt.Errorf("auth %s rejected", secret)),
		fmt.Errorf("no secret here"),
	}
	for _, in := range cases {
		got := redactSecret(in, secret)
		if in == nil {
			if got != nil {
				t.Fatalf("redactSecret(nil) = %v, want nil", got)
			}
			continue
		}
		if strings.Contains(got.Error(), secret) {
			t.Fatalf("redactSecret left the secret in %q", got.Error())
		}
	}
}
