package server

import (
	"os"
	"sync"
	"testing"
)

// TestConcurrentSessionCreationKeepsFile verifies that the file backing an
// upload session survives concurrent creation of the same session.
//
// Regression test: two goroutines creating the same session can be handed the
// same path, because findUniqueFilename is only unique at the moment it is
// called. The goroutine that lost the race removed that path, deleting the
// file the winner was still writing to, and the upload failed with a missing
// file.
//
// The race is narrow, so the test repeats it many times. Each round is
// deterministic for a correct implementation, which always keeps the file.
func TestConcurrentSessionCreationKeepsFile(t *testing.T) {
	const rounds = 50
	const goroutines = 8

	for round := 0; round < rounds; round++ {
		dir := t.TempDir()
		server := newTestServer(t, dir)
		sessionID := "test-session-concurrent-create"

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, err := server.SessionMgr.GetOrCreateSession(sessionID, "shared.bin", 4096, 1, dir); err != nil {
					t.Errorf("GetOrCreateSession failed: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()

		session, ok := server.SessionMgr.GetSession(sessionID)
		if !ok {
			t.Fatalf("round %d: session was not created", round)
		}

		// The file the session points at must still exist.
		if _, err := os.Stat(session.FilePath); err != nil {
			t.Fatalf("round %d: the session's file is missing: %v", round, err)
		}

		// Exactly one file may remain: the session's own. Any other file is a
		// leftover from a goroutine that lost the race.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("round %d: reading upload directory: %v", round, err)
		}
		if len(entries) != 1 {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			t.Fatalf("round %d: expected exactly one upload file, got %d: %v", round, len(entries), names)
		}
	}
}

// TestConcurrentSessionCreationDoesNotTruncateWinner verifies that a
// goroutine which loses the race to create a session does not truncate the
// file the winner is writing to.
//
// Regression test: the file was opened with O_TRUNC, so a goroutine that was
// handed the same path as the winner truncated the data the winner had
// already written.
func TestConcurrentSessionCreationDoesNotTruncateWinner(t *testing.T) {
	const rounds = 50
	const goroutines = 8
	marker := []byte("WINNER-DATA")

	for round := 0; round < rounds; round++ {
		dir := t.TempDir()
		server := newTestServer(t, dir)
		sessionID := "test-session-concurrent-truncate"

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				session, err := server.SessionMgr.GetOrCreateSession(sessionID, "shared.bin", 4096, 1, dir)
				if err != nil {
					t.Errorf("GetOrCreateSession failed: %v", err)
					return
				}
				// Write a marker as soon as we have the session. If another
				// goroutine truncates the winner's file during the race, this
				// marker will be lost.
				session.mu.Lock()
				fh := session.FileHandle
				session.mu.Unlock()
				if fh != nil {
					if _, err := fh.WriteAt(marker, 0); err != nil {
						t.Errorf("WriteAt failed: %v", err)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		session, ok := server.SessionMgr.GetSession(sessionID)
		if !ok {
			t.Fatalf("round %d: session was not created", round)
		}

		info, err := os.Stat(session.FilePath)
		if err != nil {
			t.Fatalf("round %d: the session's file is missing: %v", round, err)
		}
		if info.Size() != 4096 {
			t.Fatalf("round %d: the session's file is %d bytes, want 4096", round, info.Size())
		}

		got := make([]byte, len(marker))
		f, err := os.Open(session.FilePath)
		if err != nil {
			t.Fatalf("round %d: opening session file: %v", round, err)
		}
		_, _ = f.ReadAt(got, 0)
		_ = f.Close()
		for i := range marker {
			if got[i] != marker[i] {
				t.Fatalf("round %d: session file was truncated during concurrent creation (got %q at offset 0)", round, got)
			}
		}
	}
}
