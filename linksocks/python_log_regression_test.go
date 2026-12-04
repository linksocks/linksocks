package linksocks

import (
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
)

func TestWaitForLogEntriesDoesNotMissEntryBeforeListenerRegistration(t *testing.T) {
	GetLogEntries()
	t.Cleanup(func() {
		GetLogEntries()
	})

	const loggerID = "wait-registration-regression"
	entries := waitForLogEntries(100, func() {
		addLogEntry(loggerID, "registration-window")
	})

	for _, entry := range entries {
		if entry.LoggerID == loggerID && entry.Message == "registration-window" {
			return
		}
	}
	t.Fatal("log entry written between the initial poll and listener registration was missed")
}

func TestConcurrentPythonLoggerCreationUsesUniqueIDs(t *testing.T) {
	GetLogEntries()
	t.Cleanup(func() {
		GetLogEntries()
	})

	const loggerCount = 128
	var wg sync.WaitGroup
	wg.Add(loggerCount)
	for i := 0; i < loggerCount; i++ {
		go func() {
			defer wg.Done()
			logger := NewLoggerWithLevel(zerolog.InfoLevel, nil)
			logger.Info().Msg("concurrent-logger-creation-regression")
		}()
	}
	wg.Wait()

	entries := GetLogEntries()
	ids := make(map[string]struct{}, loggerCount)
	for _, entry := range entries {
		if !strings.Contains(entry.Message, "concurrent-logger-creation-regression") {
			continue
		}
		if _, exists := ids[entry.LoggerID]; exists {
			t.Fatalf("logger ID %q was assigned more than once", entry.LoggerID)
		}
		ids[entry.LoggerID] = struct{}{}
	}
	if len(ids) != loggerCount {
		t.Fatalf("recorded %d unique logger IDs, want %d", len(ids), loggerCount)
	}
}
