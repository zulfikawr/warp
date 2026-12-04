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
	"testing"
	"time"

	"github.com/zulfikawr/warp/internal/protocol"
)

// uploadPath is the URL that the upload handler accepts.
var uploadPath = protocol.UploadPathPrefix + "test-code"

// uploadChunks drives the parallel chunk upload path the same way the web UI
// does, and returns the number of chunks the server accepted.
func uploadChunks(t *testing.T, server *Server, url string, filename string, data []byte, chunkSize int) (int, error) {
	t.Helper()

	totalChunks := (len(data) + chunkSize - 1) / chunkSize
	if totalChunks == 0 {
		totalChunks = 1
	}
	sessionID := "test-session-" + strings.ReplaceAll(filename, ".", "-")

	for chunkID := 0; chunkID < totalChunks; chunkID++ {
		start := chunkID * chunkSize
		end := start + chunkSize
		if end > len(data) {
			end = len(data)
		}
		chunk := data[start:end]

		request := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(chunk))
		request.Header.Set("X-File-Name", filename)
		request.Header.Set("X-Upload-Session", sessionID)
		request.Header.Set("X-Chunk-Id", strconv.Itoa(chunkID))
		request.Header.Set("X-Chunk-Total", strconv.Itoa(totalChunks))
		request.Header.Set("X-Upload-Offset", strconv.Itoa(start))
		request.Header.Set("X-Upload-Total", strconv.Itoa(len(data)))
		request.Header.Set("Content-Type", "application/octet-stream")

		recorder := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusOK {
			return chunkID, fmt.Errorf("chunk %d rejected with HTTP %d: %s",
				chunkID, recorder.Code, strings.TrimSpace(recorder.Body.String()))
		}
	}
	return totalChunks, nil
}

// TestChunkedUploadFinalChunkIsAccepted verifies that the final chunk of a
// transfer is accepted even when it is smaller than MinChunkSize.
//
// Regression test: every chunk was validated against MinChunkSize (64KB),
// but the last chunk of a file holds only the remaining bytes, which is
// usually far less than that. The server rejected it with HTTP 400, the
// client gave up, and the file was left truncated with a hole of zero bytes
// at the end.
func TestChunkedUploadFinalChunkIsAccepted(t *testing.T) {
	dir := t.TempDir()
	chunkSize := 2 * 1024 * 1024

	// A payload whose final chunk is well under MinChunkSize.
	finalChunk := MinChunkSize - 1
	data := make([]byte, chunkSize+finalChunk)
	for i := range data {
		data[i] = byte(i % 251)
	}

	server := newTestServer(t, dir)
	filename := "small-final-chunk.bin"

	accepted, err := uploadChunks(t, server, uploadPath, filename, data, chunkSize)
	if err != nil {
		t.Fatalf("upload failed after %d chunk(s): %v", accepted, err)
	}
	if accepted != 2 {
		t.Fatalf("expected 2 chunks to be accepted, got %d", accepted)
	}

	path := filepath.Join(dir, filename)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading uploaded file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("uploaded file differs from the source: got %d bytes, want %d", len(got), len(data))
	}
}

// TestChunkedUploadFileIsClosedOnCompletion verifies that the uploaded file
// is closed once the transfer completes.
//
// Regression test: the session was never marked complete during a live
// upload, so the branch that closes the file handle never ran. The file
// stayed open in the server process, no CLOSE_WRITE event was ever emitted
// for it, and anything watching the directory for completed files never saw
// the upload.
func TestChunkedUploadFileIsClosedOnCompletion(t *testing.T) {
	dir := t.TempDir()
	chunkSize := 2 * 1024 * 1024
	data := make([]byte, chunkSize+4096)
	for i := range data {
		data[i] = byte(i % 251)
	}

	server := newTestServer(t, dir)
	filename := "close-on-complete.bin"

	if _, err := uploadChunks(t, server, uploadPath, filename, data, chunkSize); err != nil {
		t.Fatalf("upload failed: %v", err)
	}

	path := filepath.Join(dir, filename)

	// The file must become closed shortly after the last chunk arrives.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if !fileIsOpen(t, path) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("uploaded file was still open after the transfer completed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// fileIsOpen reports whether any process still holds the file open.
func fileIsOpen(t *testing.T, path string) bool {
	t.Helper()

	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot inspect /proc/self/fd: %v", err)
	}
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err != nil {
			continue
		}
		if target == path {
			return true
		}
	}
	return false
}

// newTestServer builds a Server whose upload handler writes into dir.
func newTestServer(t *testing.T, dir string) *Server {
	t.Helper()

	server := &Server{
		Port:         0,
		Code:         "test-code",
		UploadDir:    dir,
		HostMode:     true,
		MaxCacheSize: 100 * 1024 * 1024,
	}
	server.AuthMgr = NewAuthManager(server.Code)
	server.SessionMgr = NewSessionManager(server)
	server.RateLimitMgr = NewRateLimitManager(0)
	server.ChunkSize = 2 * 1024 * 1024
	server.MaxConcurrent = 3

	mux := http.NewServeMux()
	mux.HandleFunc(uploadPath, server.handleUpload)
	server.httpServer = &http.Server{Handler: mux}

	return server
}

// TestUploadChunkRejectsUndersizedNonFinalChunk verifies that the relaxed
// minimum size rule does not weaken validation for chunks that are not the
// last one.
func TestUploadChunkRejectsUndersizedNonFinalChunk(t *testing.T) {
	dir := t.TempDir()
	server := newTestServer(t, dir)

	chunk := make([]byte, 1024)
	request := httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(chunk))
	request.Header.Set("X-File-Name", "undersized.bin")
	request.Header.Set("X-Upload-Session", "test-session-undersized")
	request.Header.Set("X-Chunk-Id", "0")
	request.Header.Set("X-Chunk-Total", "3")
	request.Header.Set("X-Upload-Offset", "0")
	request.Header.Set("X-Upload-Total", strconv.Itoa(3*2097152))
	request.Header.Set("Content-Type", "application/octet-stream")

	recorder := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for an undersized non-final chunk, got %d", recorder.Code)
	}
}

// TestUploadChunkRejectsOversizedFinalChunk verifies that the maximum chunk
// size is still enforced for the final chunk.
func TestUploadChunkRejectsOversizedFinalChunk(t *testing.T) {
	dir := t.TempDir()
	server := newTestServer(t, dir)

	// A body larger than MaxChunkSize must be rejected.
	chunk := make([]byte, MaxChunkSize+1)
	request := httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(chunk))
	request.Header.Set("X-File-Name", "oversized.bin")
	request.Header.Set("X-Upload-Session", "test-session-oversized")
	request.Header.Set("X-Chunk-Id", "0")
	request.Header.Set("X-Chunk-Total", "1")
	request.Header.Set("X-Upload-Offset", "0")
	request.Header.Set("X-Upload-Total", strconv.Itoa(len(chunk)))
	request.Header.Set("Content-Type", "application/octet-stream")

	recorder := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for an oversized final chunk, got %d", recorder.Code)
	}
}

// TestChunkedUploadSingleSmallFile verifies that a file smaller than one
// chunk is uploaded correctly, which is the case where the only chunk is
// also the final one.
func TestChunkedUploadSingleSmallFile(t *testing.T) {
	dir := t.TempDir()
	chunkSize := 2 * 1024 * 1024
	data := []byte("a small audiobook chapter")

	server := newTestServer(t, dir)
	filename := "single-small.bin"

	if _, err := uploadChunks(t, server, uploadPath, filename, data, chunkSize); err != nil {
		t.Fatalf("upload failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dir, filename))
	if err != nil {
		t.Fatalf("reading uploaded file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("uploaded file differs from the source: got %q, want %q", got, data)
	}
}

// TestChunkedUploadEmptyFinalChunk verifies that an empty final chunk does
// not leave a stray file behind when the payload is an exact multiple of the
// chunk size.
func TestChunkedUploadExactMultiple(t *testing.T) {
	dir := t.TempDir()
	chunkSize := 2 * 1024 * 1024
	data := make([]byte, chunkSize*2)
	for i := range data {
		data[i] = byte(i % 251)
	}

	server := newTestServer(t, dir)
	filename := "exact-multiple.bin"

	if _, err := uploadChunks(t, server, uploadPath, filename, data, chunkSize); err != nil {
		t.Fatalf("upload failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dir, filename))
	if err != nil {
		t.Fatalf("reading uploaded file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("uploaded file differs from the source: got %d bytes, want %d", len(got), len(data))
	}
}

// TestWriteChunkMarksSessionComplete verifies that a session is flagged
// complete once every chunk has been written.
//
// Regression test: session.complete was only ever set on the checkpoint
// restore path, never during a live upload. The upload handler relies on
// isComplete() to close the file handle and release the session, so without
// this the uploaded file stayed open forever and no CLOSE_WRITE event was
// ever emitted for it.
func TestWriteChunkMarksSessionComplete(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upload.bin")

	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}
	defer file.Close()

	session := &uploadSession{
		SessionID:     "test-session",
		Filename:      "upload.bin",
		TotalSize:     10,
		TotalChunks:   2,
		ChunksWritten: make(map[int]bool),
		FilePath:      path,
		FileHandle:    file,
	}

	if session.isComplete() {
		t.Fatal("session reported complete before any chunk was written")
	}

	if err := session.writeChunk(0, 0, []byte("12345")); err != nil {
		t.Fatalf("writeChunk(0) failed: %v", err)
	}
	if session.isComplete() {
		t.Fatal("session reported complete with only 1 of 2 chunks written")
	}

	if err := session.writeChunk(1, 5, []byte("67890")); err != nil {
		t.Fatalf("writeChunk(1) failed: %v", err)
	}
	if !session.isComplete() {
		t.Fatal("session not marked complete after the final chunk was written")
	}
}

// TestValidateChunkSizeForPosition verifies that the final chunk of a
// transfer may be smaller than MinChunkSize, while other chunks may not.
//
// Regression test: the final chunk was rejected whenever the file size was
// not an exact multiple of the chunk size, truncating the upload.
func TestValidateChunkSizeForPosition(t *testing.T) {
	small := int64(MinChunkSize - 1)

	if err := ValidateChunkSizeForPosition(small, false); err == nil {
		t.Error("expected a non-final chunk below MinChunkSize to be rejected")
	}
	if err := ValidateChunkSizeForPosition(small, true); err != nil {
		t.Errorf("expected the final chunk to be allowed below MinChunkSize, got: %v", err)
	}
	if err := ValidateChunkSizeForPosition(MinChunkSize, false); err != nil {
		t.Errorf("expected a non-final chunk of exactly MinChunkSize to be accepted, got: %v", err)
	}
	if err := ValidateChunkSizeForPosition(int64(MaxChunkSize)+1, true); err == nil {
		t.Error("expected an oversized final chunk to be rejected")
	}
}

// TestValidateChunkSizeRejectsUndersizedChunk verifies that the original
// minimum chunk size rule is still applied to a regular chunk.
func TestValidateChunkSizeRejectsUndersizedChunk(t *testing.T) {
	if err := ValidateChunkSize(int64(MinChunkSize - 1)); err == nil {
		t.Error("expected a chunk below MinChunkSize to be rejected")
	}
	if err := ValidateChunkSize(MinChunkSize); err != nil {
		t.Errorf("expected a chunk of exactly MinChunkSize to be accepted, got: %v", err)
	}
	if err := ValidateChunkSize(int64(MaxChunkSize) + 1); err == nil {
		t.Error("expected a chunk above MaxChunkSize to be rejected")
	}
}

// TestUploadChunkRejectsShortBody verifies that a chunk whose body is shorter
// than the bytes expected at its offset is rejected before being recorded.
// Regression test for Sourcery review: incomplete chunks could be marked
// written, completing the session with missing data.
func TestUploadChunkRejectsShortBody(t *testing.T) {
	dir := t.TempDir()
	server := newTestServer(t, dir)

	// Final chunk declares 1024 bytes remaining but sends only 100.
	request := httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(make([]byte, 100)))
	request.Header.Set("X-File-Name", "short.bin")
	request.Header.Set("X-Upload-Session", "test-session-short")
	request.Header.Set("X-Chunk-Id", "0")
	request.Header.Set("X-Chunk-Total", "1")
	request.Header.Set("X-Upload-Offset", "0")
	request.Header.Set("X-Upload-Total", "1024")
	request.Header.Set("Content-Type", "application/octet-stream")

	recorder := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for short chunk body, got %d: %s", recorder.Code, recorder.Body.String())
	}

	if _, err := os.Stat(filepath.Join(dir, "short.bin")); err == nil {
		// File may exist from session creation, but session must not be complete.
		session, ok := server.SessionMgr.GetSession("test-session-short")
		if ok && session.isComplete() {
			t.Fatal("session must not be complete after a short chunk was rejected")
		}
	}
}

// TestUploadChunkRejectsMismatchedSessionMetadata verifies that a request
// cannot reuse an existing session ID with different chunk totals.
// Regression test for Sourcery review: mismatched metadata could cause a
// chunk to be misclassified as final or complete the session early.
func TestUploadChunkRejectsMismatchedSessionMetadata(t *testing.T) {
	dir := t.TempDir()
	server := newTestServer(t, dir)
	chunkSize := 2 * 1024 * 1024
	data := make([]byte, chunkSize+1024)

	// Create a valid session with 2 chunks.
	request := httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(data[:chunkSize]))
	request.Header.Set("X-File-Name", "meta.bin")
	request.Header.Set("X-Upload-Session", "test-session-meta")
	request.Header.Set("X-Chunk-Id", "0")
	request.Header.Set("X-Chunk-Total", "2")
	request.Header.Set("X-Upload-Offset", "0")
	request.Header.Set("X-Upload-Total", strconv.Itoa(len(data)))
	request.Header.Set("Content-Type", "application/octet-stream")
	recorder := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("initial chunk failed: %d %s", recorder.Code, recorder.Body.String())
	}

	// Reuse the same session ID but lie about total chunks.
	bad := make([]byte, 1024)
	request = httptest.NewRequest(http.MethodPost, uploadPath, bytes.NewReader(bad))
	request.Header.Set("X-File-Name", "meta.bin")
	request.Header.Set("X-Upload-Session", "test-session-meta")
	request.Header.Set("X-Chunk-Id", "1")
	request.Header.Set("X-Chunk-Total", "1")
	request.Header.Set("X-Upload-Offset", strconv.Itoa(chunkSize))
	request.Header.Set("X-Upload-Total", strconv.Itoa(len(data)))
	request.Header.Set("Content-Type", "application/octet-stream")
	recorder = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for mismatched chunk total, got %d: %s", recorder.Code, recorder.Body.String())
	}
}
