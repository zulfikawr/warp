package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/zulfikawr/warp/internal/logging"
	"github.com/zulfikawr/warp/internal/metrics"
	"github.com/zulfikawr/warp/internal/progress"
	"go.uber.org/zap"
)

// handleParallelChunk processes a single chunk in a parallel upload session
func (s *Server) handleParallelChunk(w http.ResponseWriter, r *http.Request, filename, sessionID, chunkIDStr, chunkTotalStr, offsetStr, dest string) {
	chunkStartTime := time.Now()
	metrics.ParallelUploadWorkers.Inc()
	defer metrics.ParallelUploadWorkers.Dec()

	// Validate session ID
	if err := ValidateSessionID(sessionID); err != nil {
		logging.Warn("Invalid session ID", zap.String("session_id", sessionID), zap.Error(err))
		http.Error(w, fmt.Sprintf("invalid session ID: %v", err), http.StatusBadRequest)
		return
	}

	// Parse chunk metadata
	chunkID, err := strconv.Atoi(chunkIDStr)
	if err != nil {
		http.Error(w, "invalid chunk id", http.StatusBadRequest)
		return
	}

	chunkTotal, err := strconv.Atoi(chunkTotalStr)
	if err != nil {
		http.Error(w, "invalid chunk total", http.StatusBadRequest)
		return
	}

	// Validate total chunks
	if err := ValidateTotalChunks(chunkTotal); err != nil {
		logging.Warn("Invalid total chunks", zap.Int("total", chunkTotal), zap.Error(err))
		http.Error(w, fmt.Sprintf("invalid total chunks: %v", err), http.StatusBadRequest)
		return
	}

	// Validate chunk ID against the request's own total first so that the
	// session lookup is only done for structurally plausible requests.
	if err := ValidateChunkID(chunkID, chunkTotal); err != nil {
		logging.Warn("Invalid chunk ID", zap.Int("chunk_id", chunkID), zap.Int("total", chunkTotal), zap.Error(err))
		http.Error(w, fmt.Sprintf("invalid chunk ID: %v", err), http.StatusBadRequest)
		return
	}

	offset, err := strconv.ParseInt(offsetStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid offset", http.StatusBadRequest)
		return
	}

	totalSize := int64(0)
	if totalHeader := r.Header.Get("X-Upload-Total"); totalHeader != "" {
		totalSize, _ = strconv.ParseInt(totalHeader, 10, 64)
	}

	// Get or create upload session before trusting the request's chunk metadata.
	// The session holds the canonical total size / chunk count for the upload.
	session, err := s.SessionMgr.GetOrCreateSession(sessionID, filename, totalSize, chunkTotal, dest)
	if err != nil {
		logging.Error("Failed to create session", zap.String("session_id", sessionID[:8]), zap.String("filename", filename), zap.Error(err))
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}

	// Reject requests whose metadata disagrees with the existing session.
	session.mu.Lock()
	canonicalTotalSize := session.TotalSize
	canonicalTotalChunks := session.TotalChunks
	session.mu.Unlock()

	if totalSize > 0 && canonicalTotalSize > 0 && totalSize != canonicalTotalSize {
		http.Error(w, "upload total does not match session", http.StatusBadRequest)
		return
	}
	if chunkTotal != canonicalTotalChunks {
		http.Error(w, "chunk total does not match session", http.StatusBadRequest)
		return
	}
	if err := ValidateChunkID(chunkID, canonicalTotalChunks); err != nil {
		logging.Warn("Invalid chunk ID for session", zap.Int("chunk_id", chunkID), zap.Int("total", canonicalTotalChunks), zap.Error(err))
		http.Error(w, fmt.Sprintf("invalid chunk ID: %v", err), http.StatusBadRequest)
		return
	}
	if canonicalTotalSize > 0 {
		if err := ValidateOffset(offset, canonicalTotalSize); err != nil {
			logging.Warn("Invalid offset", zap.Int64("offset", offset), zap.Int64("total_size", canonicalTotalSize), zap.Error(err))
			http.Error(w, fmt.Sprintf("invalid offset: %v", err), http.StatusBadRequest)
			return
		}
	}

	expectedLen, err := s.expectedChunkLength(chunkID, offset, canonicalTotalSize, canonicalTotalChunks)
	if err != nil {
		logging.Warn("Invalid chunk metadata", zap.Int("chunk_id", chunkID), zap.Int64("offset", offset), zap.Error(err))
		http.Error(w, fmt.Sprintf("invalid chunk metadata: %v", err), http.StatusBadRequest)
		return
	}

	// Validate the declared Content-Length before reading the body.
	if r.ContentLength > 0 {
		if r.ContentLength > MaxChunkSize {
			logging.Warn("Invalid chunk size", zap.Int64("size", r.ContentLength))
			http.Error(w, fmt.Sprintf("invalid chunk size: chunk size too large: %d bytes (max: %d)", r.ContentLength, MaxChunkSize), http.StatusBadRequest)
			return
		}
		if expectedLen >= 0 {
			if r.ContentLength != expectedLen {
				logging.Warn("Chunk Content-Length does not match expected size", zap.Int64("content_length", r.ContentLength), zap.Int64("expected", expectedLen))
				http.Error(w, fmt.Sprintf("invalid chunk size: expected %d bytes, got %d", expectedLen, r.ContentLength), http.StatusBadRequest)
				return
			}
		} else {
			// Unknown total size: fall back to basic validation.
			isFinalChunk := chunkID == canonicalTotalChunks-1
			if err := ValidateChunkSizeForPosition(r.ContentLength, isFinalChunk); err != nil {
				logging.Warn("Invalid chunk size", zap.Int64("size", r.ContentLength), zap.Error(err))
				http.Error(w, fmt.Sprintf("invalid chunk size: %v", err), http.StatusBadRequest)
				return
			}
		}
	}

	// Read chunk data. Always cap to the expected size (or MaxChunkSize+1 when
	// unknown) to prevent oversized reads.
	readLimit := expectedLen
	if readLimit < 0 || readLimit > MaxChunkSize {
		readLimit = MaxChunkSize
	}
	chunkData, err := io.ReadAll(io.LimitReader(r.Body, readLimit+1))
	if err != nil {
		logging.Error("Failed to read chunk", zap.Int("chunk_id", chunkID), zap.String("session_id", sessionID[:8]), zap.Error(err))
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	if expectedLen >= 0 {
		if int64(len(chunkData)) != expectedLen {
			logging.Warn("Chunk body length does not match expected size", zap.Int("actual", len(chunkData)), zap.Int64("expected", expectedLen), zap.Int("chunk_id", chunkID))
			http.Error(w, fmt.Sprintf("invalid chunk size: expected %d bytes, got %d", expectedLen, len(chunkData)), http.StatusBadRequest)
			return
		}
	} else {
		// Unknown total size: reject empty bodies and enforce basic limits.
		isFinalChunk := chunkID == canonicalTotalChunks-1
		if int64(len(chunkData)) > MaxChunkSize {
			http.Error(w, "invalid chunk size: chunk size too large", http.StatusBadRequest)
			return
		}
		if len(chunkData) == 0 && !(isFinalChunk && canonicalTotalChunks == 1) {
			http.Error(w, "invalid chunk size: empty chunk body", http.StatusBadRequest)
			return
		}
		if !isFinalChunk && int64(len(chunkData)) < MinChunkSize {
			http.Error(w, fmt.Sprintf("invalid chunk size: chunk size too small: %d bytes (min: %d)", len(chunkData), MinChunkSize), http.StatusBadRequest)
			return
		}
	}

	// Write chunk to file
	if err := session.writeChunk(chunkID, offset, chunkData); err != nil {
		logging.Error("Failed to write chunk", zap.Int("chunk_id", chunkID), zap.String("session_id", sessionID[:8]), zap.Error(err))
		metrics.ChunkUploadsTotal.WithLabelValues("error").Inc()
		http.Error(w, "write error", http.StatusInternalServerError)
		return
	}

	// Record chunk timing metrics. Success/failure outcome is recorded once the
	// request outcome is known.
	chunkDuration := time.Since(chunkStartTime).Seconds()
	metrics.ChunkUploadDuration.Observe(chunkDuration)

	// Track cumulative chunk timing for this file
	s.SessionMgr.AddChunkDuration(filename, time.Since(chunkStartTime))

	complete := session.isComplete()
	if complete {
		// Finalize the file before acknowledging completion so that a
		// sync/close failure is reported to the client instead of being
		// mistaken for a successful upload.
		session.mu.Lock()
		var closeErr error
		if session.FileHandle != nil {
			if err := session.FileHandle.Sync(); err != nil {
				closeErr = err
			}
			if err := session.FileHandle.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
			session.FileHandle = nil
		}
		session.mu.Unlock()
		if closeErr != nil {
			logging.Error("Failed to finalize completed upload", zap.String("session_id", sessionID[:8]), zap.Error(closeErr))
			metrics.ChunkUploadsTotal.WithLabelValues("error").Inc()
			http.Error(w, "failed to finalize upload", http.StatusInternalServerError)
			return
		}

		// Delete the checkpoint once the upload is complete. Clear the
		// session's checkpoint pointer first so concurrent/retried completion
		// requests do not decrement the gauge twice and asynchronous
		// persistence cannot recreate a completed checkpoint.
		session.mu.Lock()
		cp := session.checkpoint
		session.checkpoint = nil
		session.mu.Unlock()
		if cp != nil {
			if stateMgr := s.SessionMgr.GetStateManager(); stateMgr != nil {
				if err := stateMgr.DeleteCheckpoint(sessionID); err != nil {
					logging.Warn("Failed to delete completed checkpoint", zap.String("session_id", sessionID[:8]), zap.Error(err))
				} else {
					metrics.CheckpointCleanups.WithLabelValues("completed").Inc()
				}
			}
			metrics.ActiveCheckpoints.Dec()
		}

		// Force final progress update to ensure it reaches 100%
		if s.ProgressChan != nil {
			s.ProgressChan <- progress.Progress{
				FileName:         filepath.Base(session.FilePath),
				TransferredBytes: session.TotalSize,
				TotalBytes:       session.TotalSize,
				IsComplete:       true,
			}
		}

		// Schedule cleanup after a delay
		go func() {
			time.Sleep(30 * time.Second)
			s.SessionMgr.CleanupSession(sessionID)
		}()
	} else {
		// Persist session checkpoint (every 5 chunks). Do not persist once
		// complete to avoid recreating a deleted checkpoint.
		session.mu.Lock()
		chunkCount := len(session.ChunksWritten)
		session.mu.Unlock()
		if chunkCount%5 == 0 {
			go func() {
				persistStart := time.Now()
				if err := s.SessionMgr.PersistUploadSession(session, s.NoEncrypt); err != nil {
					logging.Warn("Failed to persist upload session",
						zap.String("session_id", sessionID[:8]),
						zap.Error(err))
					metrics.CheckpointSaveErrors.Inc()
				} else {
					persistDuration := time.Since(persistStart).Seconds()
					metrics.CheckpointSaveDuration.Observe(persistDuration)
					metrics.CheckpointSavesTotal.Inc()
				}
			}()
		}
	}

	metrics.ChunkUploadsTotal.WithLabelValues("success").Inc()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	response := map[string]interface{}{
		"success":  true,
		"filename": filepath.Base(session.FilePath),
		"received": len(chunkData),
		"chunk_id": chunkID,
		"complete": complete,
	}

	_ = json.NewEncoder(w).Encode(response)
}

// expectedChunkLength returns the exact number of bytes a chunk at the given
// offset is expected to contain, using the session's canonical size metadata.
// This prevents short or oversized bodies from being recorded as complete chunks.
// If the total size is unknown, it returns (-1, nil) and the caller should
// fall back to basic size validation.
func (s *Server) expectedChunkLength(chunkID int, offset, totalSize int64, totalChunks int) (int64, error) {
	if totalChunks <= 0 {
		return 0, fmt.Errorf("invalid total chunks: %d", totalChunks)
	}

	// Empty file: a single zero-byte chunk.
	if totalSize == 0 {
		if totalChunks == 1 && chunkID == 0 && offset == 0 {
			return 0, nil
		}
		// Unknown total size - cannot strictly validate length.
		return -1, nil
	}

	chunkSize := int64(s.ChunkSize)
	if chunkSize <= 0 {
		chunkSize = 2 * 1024 * 1024
	}

	expectedTotalChunks := int((totalSize + chunkSize - 1) / chunkSize)
	if expectedTotalChunks <= 0 {
		expectedTotalChunks = 1
	}
	if totalChunks != expectedTotalChunks {
		return 0, fmt.Errorf("chunk total %d does not match expected %d for size %d", totalChunks, expectedTotalChunks, totalSize)
	}

	expectedOffset := int64(chunkID) * chunkSize
	if offset != expectedOffset {
		return 0, fmt.Errorf("offset %d does not match chunk %d (expected %d)", offset, chunkID, expectedOffset)
	}

	lastChunk := chunkID == totalChunks-1
	var expected int64
	if lastChunk {
		expected = totalSize - offset
	} else {
		expected = chunkSize
	}

	if expected < 0 || expected > MaxChunkSize {
		return 0, fmt.Errorf("chunk length %d out of range", expected)
	}
	if !lastChunk && expected < MinChunkSize {
		return 0, fmt.Errorf("non-final chunk too small: %d", expected)
	}

	return expected, nil
}

// writeChunk writes a chunk of data to the appropriate file position
func (session *uploadSession) writeChunk(chunkID int, offset int64, data []byte) error {
	session.mu.Lock()

	// Check if chunk was already written (idempotent)
	alreadyWritten := session.ChunksWritten[chunkID]
	if !alreadyWritten {
		n, err := session.FileHandle.WriteAt(data, offset)
		if err != nil {
			session.mu.Unlock()
			return fmt.Errorf("write failed: %w", err)
		}
		if n != len(data) {
			session.mu.Unlock()
			return fmt.Errorf("incomplete write: wrote %d of %d bytes", n, len(data))
		}

		session.ChunksWritten[chunkID] = true
		session.LastActivity = time.Now()
	}

	// Mark the session complete as soon as the final chunk has been written.
	// The upload path relies on this to close the file handle, release the
	// session and signal completion to watchers (e.g. inotify CLOSE_WRITE).
	// Without it the file stays open and the transfer is never finalized.
	if len(session.ChunksWritten) >= session.TotalChunks {
		session.complete = true
	}

	// Emit progress event
	if session.server != nil && session.server.ProgressChan != nil {
		isComplete := len(session.ChunksWritten) >= session.TotalChunks
		var receivedBytes int64
		if isComplete {
			receivedBytes = session.TotalSize
		} else {
			chunkSize := session.TotalSize / int64(session.TotalChunks)
			receivedBytes = int64(len(session.ChunksWritten)) * chunkSize
			if receivedBytes > session.TotalSize {
				receivedBytes = session.TotalSize
			}
		}

		// Calculate speed and ETA
		elapsed := time.Since(session.StartTime).Seconds()
		var speed float64
		var eta time.Duration
		if elapsed > 0 && receivedBytes > 0 {
			speed = float64(receivedBytes) / elapsed // bytes per second
			if speed > 0 && receivedBytes < session.TotalSize {
				remaining := session.TotalSize - receivedBytes
				etaSeconds := float64(remaining) / speed
				eta = time.Duration(etaSeconds * float64(time.Second))
			}
		}

		session.server.ProgressChan <- progress.Progress{
			FileName:         filepath.Base(session.FilePath),
			TransferredBytes: receivedBytes,
			TotalBytes:       session.TotalSize,
			IsComplete:       isComplete,
			SpeedBytesPerSec: speed,
			ETA:              eta,
			StartTime:        session.StartTime,
		}
	}

	session.mu.Unlock()
	return nil
}
