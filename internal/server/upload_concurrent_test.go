package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestChunkedUploadConcurrentChunks verifies that a transfer whose chunks are
// delivered concurrently is assembled correctly and closed exactly once.
//
// Regression test: the session was never marked complete during a live
// upload, so the branch that closes the file handle never ran. The file
// stayed open in the server process and no CLOSE_WRITE event was emitted.
func TestChunkedUploadConcurrentChunks(t *testing.T) {
	dir := t.TempDir()
	chunkSize := 2 * 1024 * 1024

	// Six chunks, the last one small so the final chunk rule applies too.
	const chunkCount = 6
	data := make([]byte, chunkSize*(chunkCount-1)+1000)
	for i := range data {
		data[i] = byte(i % 251)
	}

	server := newTestServer(t, dir)
	filename := "concurrent.bin"
	sessionID := "test-session-concurrent"

	var wg sync.WaitGroup
	errs := make(chan error, chunkCount)

	for chunkID := 0; chunkID < chunkCount; chunkID++ {
		wg.Add(1)
		go func(chunkID int) {
			defer wg.Done()

			start := chunkID * chunkSize
			end := start + chunkSize
			if end > len(data) {
				end = len(data)
			}
			chunk := data[start:end]

			request := httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(chunk))
			request.Header.Set("X-File-Name", filename)
			request.Header.Set("X-Upload-Session", sessionID)
			request.Header.Set("X-Chunk-Id", strconv.Itoa(chunkID))
			request.Header.Set("X-Chunk-Total", strconv.Itoa(chunkCount))
			request.Header.Set("X-Upload-Offset", strconv.Itoa(start))
			request.Header.Set("X-Upload-Total", strconv.Itoa(len(data)))
			request.Header.Set("Content-Type", "application/octet-stream")

			recorder := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(recorder, request)

			if recorder.Code != http.StatusOK {
				errs <- fmt.Errorf("chunk %d rejected with HTTP %d: %s",
					chunkID, recorder.Code, strings.TrimSpace(recorder.Body.String()))
			}
		}(chunkID)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent upload failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dir, filename))
	if err != nil {
		t.Fatalf("reading uploaded file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("uploaded file differs from the source: got %d bytes, want %d", len(got), len(data))
	}

	deadline := time.Now().Add(2 * time.Second)
	for fileIsOpen(t, filepath.Join(dir, filename)) {
		if time.Now().After(deadline) {
			t.Fatal("uploaded file was still open after the transfer completed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
