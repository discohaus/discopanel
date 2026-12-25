package transfer

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/discohaus/discopanel/pkg/logger"
)

func newUploadManager(t *testing.T) *UploadManager {
	t.Helper()
	log := logger.New()
	log.SetOutput(io.Discard)
	m := NewUploadManager(t.TempDir(), time.Minute, 0, log)
	t.Cleanup(m.Stop)
	return m
}

func newUpload(t *testing.T, m *UploadManager, size int64) *UploadSession {
	t.Helper()
	s, err := m.InitSession("upload.bin", size, 4)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func checkUpload(t *testing.T, m *UploadManager, s *UploadSession, want []byte) {
	t.Helper()
	received, total, _, _, done, path, err := m.GetSessionStatus(s.ID)
	if err != nil || !done || received != total || received != int64(len(want)) {
		t.Fatalf("status: %d/%d, completed=%v, err=%v", received, total, done, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(want) {
		t.Fatalf("SHA-256: got %x, want %x", sha256.Sum256(got), sha256.Sum256(want))
	}
}

func TestWriteStreamRejectsInvalidOffsetsAndOverrun(t *testing.T) {
	m := newUploadManager(t)
	s := newUpload(t, m, 8)
	for _, offset := range []int64{7, -1, 8, 9} {
		n, done, err := m.WriteStream(s.ID, strings.NewReader("x"), offset)
		if !errors.Is(err, ErrInvalidOffset) || n != 0 || done {
			t.Fatalf("offset %d: got (%d, %v, %v)", offset, n, done, err)
		}
	}
	received, _, _, _, done, path, err := m.GetSessionStatus(s.ID)
	if err != nil || received != 0 || done || path != "" {
		t.Fatalf("invalid offset changed status: %d, %v, %q, %v", received, done, path, err)
	}
	n, done, err := m.WriteStream(s.ID, io.MultiReader(strings.NewReader("abc"), strings.NewReader("defghi")), 0)
	if !errors.Is(err, ErrFileTooLarge) || n != 3 || done {
		t.Fatalf("overrun: got (%d, %v, %v)", n, done, err)
	}
	n, done, err = m.WriteStream(s.ID, strings.NewReader("defgh"), 3)
	if err != nil || n != 5 || !done {
		t.Fatalf("resume: got (%d, %v, %v)", n, done, err)
	}
	checkUpload(t, m, s, []byte("abcdefgh"))
}

func TestWriteStreamResume(t *testing.T) {
	m := newUploadManager(t)
	data := bytes.Repeat([]byte("abcd1234"), 70000)
	s := newUpload(t, m, int64(len(data)))
	n, done, err := m.WriteStream(s.ID, bytes.NewReader(data[:4]), 0)
	if err != nil || n != 4 || done {
		t.Fatalf("first chunk: got (%d, %v, %v)", n, done, err)
	}

	// A disconnected PUT may have already written part of the next chunk.
	partial := io.MultiReader(bytes.NewReader(data[4:31]), iotest.ErrReader(io.ErrUnexpectedEOF))
	n, done, err = m.WriteStream(s.ID, partial, 4)
	if !errors.Is(err, io.ErrUnexpectedEOF) || n != 27 || done {
		t.Fatalf("interrupted chunk: got (%d, %v, %v)", n, done, err)
	}
	n, done, err = m.WriteStream(s.ID, strings.NewReader("stale"), 4)
	if !errors.Is(err, ErrInvalidOffset) || n != 0 || done {
		t.Fatalf("stale retry: got (%d, %v, %v)", n, done, err)
	}
	offset, _, _, _, done, _, err := m.GetSessionStatus(s.ID)
	if err != nil || done || offset != 31 {
		t.Fatalf("resume status: %d, %v, %v", offset, done, err)
	}
	n, done, err = m.WriteStream(s.ID, iotest.DataErrReader(bytes.NewReader(data[offset:])), offset)
	if err != nil || !done || n != int64(len(data))-offset {
		t.Fatalf("resume: got (%d, %v, %v)", n, done, err)
	}
	if _, done, err := m.WriteStream(s.ID, bytes.NewReader(data), 0); !errors.Is(err, ErrSessionCompleted) || !done {
		t.Fatalf("completed retry: got (%v, %v)", done, err)
	}
	checkUpload(t, m, s, data)
}

func TestWriteStreamEmpty(t *testing.T) {
	m := newUploadManager(t)
	s := newUpload(t, m, 0)
	if n, done, err := m.WriteStream(s.ID, bytes.NewReader(nil), 0); err != nil || !done || n != 0 {
		t.Fatalf("empty stream: got (%d, %v, %v)", n, done, err)
	}
	checkUpload(t, m, s, nil)
}

func TestUploadModesCannotMix(t *testing.T) {
	m := newUploadManager(t)
	s := newUpload(t, m, 8)
	for range 2 {
		if done, err := m.WriteChunk(s.ID, 1, []byte("efgh")); err != nil || done {
			t.Fatalf("indexed chunk: got (%v, %v)", done, err)
		}
	}
	if _, done, err := m.WriteStream(s.ID, strings.NewReader("ijkl"), 4); !errors.Is(err, ErrUploadConflict) || done {
		t.Fatalf("sparse indexed prefix: got (%v, %v)", done, err)
	}
	if done, err := m.WriteChunk(s.ID, 0, []byte("abcd")); err != nil || !done {
		t.Fatalf("indexed completion: got (%v, %v)", done, err)
	}
	checkUpload(t, m, s, []byte("abcdefgh"))

	s = newUpload(t, m, 8)
	if _, _, err := m.WriteStream(s.ID, strings.NewReader("abcd"), 0); err != nil {
		t.Fatal(err)
	}
	if done, err := m.WriteChunk(s.ID, 0, []byte("xxxx")); !errors.Is(err, ErrUploadConflict) || done {
		t.Fatalf("indexed overwrite: got (%v, %v)", done, err)
	}
}

func TestWriteStreamLifecycle(t *testing.T) {
	for _, action := range []string{"cancel", "expire", "cleanup", "competing writers"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newUploadManager(t)
				s := newUpload(t, m, 4)
				r, w := io.Pipe()
				defer w.Close()
				var n int64
				var done bool
				var err error
				go func() {
					defer r.Close()
					n, done, err = m.WriteStream(s.ID, r, 0)
				}()
				if _, err := io.WriteString(w, "data"); err != nil {
					t.Fatal(err)
				}
				// Stop the stream between its last WriteAt and the EOF that finalizes it.
				synctest.Wait()
				received, _, _, _, completed, _, statusErr := m.GetSessionStatus(s.ID)
				if statusErr != nil || received != 4 || completed {
					t.Fatalf("active status: %d, %v, %v", received, completed, statusErr)
				}

				wantErr := ErrSessionNotFound
				switch action {
				case "cancel":
					if err := m.Cancel(s.ID); err != nil {
						t.Fatal(err)
					}
				case "expire":
					// Advance the store's periodic cleanup ticker while Read is blocked.
					time.Sleep(6 * time.Minute)
					synctest.Wait()
					wantErr = ErrSessionExpired
				case "cleanup":
					if err := m.CleanupSession(s.ID); err != nil {
						t.Fatal(err)
					}
				case "competing writers":
					if _, _, err := m.WriteStream(s.ID, strings.NewReader("xxxx"), 0); !errors.Is(err, ErrUploadConflict) {
						t.Fatalf("competing stream: %v", err)
					}
					if _, err := m.WriteChunk(s.ID, 0, []byte("xxxx")); !errors.Is(err, ErrUploadConflict) {
						t.Fatalf("competing chunk: %v", err)
					}
					wantErr = nil
				}
				if wantErr != nil {
					if _, ok := m.store.get(s.ID); ok || s.file == nil {
						t.Fatal("expected session removal with file still owned by active stream")
					}
				}
				w.Close()
				synctest.Wait()
				if n != 4 || done != (wantErr == nil) || !errors.Is(err, wantErr) || s.file != nil {
					t.Fatalf("stream: got (%d, %v, %v), file=%v", n, done, err, s.file)
				}
				if wantErr == nil {
					checkUpload(t, m, s, []byte("data"))
				} else if action != "cleanup" {
					if _, err := os.Stat(s.TempPath); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("released temp file: %v", err)
					}
				}
			})
		})
	}
}

func TestWriteStreamCancelStress(t *testing.T) {
	m := newUploadManager(t)
	data := bytes.Repeat([]byte("x"), 512*1024)
	for range 100 {
		s := newUpload(t, m, int64(len(data)))
		r, w := io.Pipe()
		result := make(chan error, 1)
		go func() {
			defer r.Close()
			_, done, err := m.WriteStream(s.ID, io.MultiReader(r, bytes.NewReader(data[1:])), 0)
			if done != (err == nil) {
				t.Errorf("inconsistent completion: %v, %v", done, err)
			}
			result <- err
		}()
		// Ensure the stream is active, then race the remaining writes against cancellation.
		if _, err := w.Write(data[:1]); err != nil {
			t.Fatal(err)
		}
		w.Close()
		if err := m.Cancel(s.ID); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil && !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("unexpected stream error: %v", err)
		}
		if _, err := os.Stat(s.TempPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cancelled temp file: %v", err)
		}
	}
}
