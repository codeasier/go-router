package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/codeasier/go-router/internal/attemptlog"
)

// Retain exact per-intent binding checks while allowing final observations to
// be appended between inference calls. Validate every record, not just intents.
func journalIntentLines(t *testing.T, data []byte) [][]byte {
	t.Helper()
	rows := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(rows) == 0 || string(rows[0]) != "go-router/dispatch-intents/v1" {
		t.Fatal("invalid journal header")
	}
	intents := [][]byte{rows[0]}
	for _, row := range rows[1:] {
		hash, raw, ok := bytes.Cut(row, []byte("\t"))
		sum := sha256.Sum256(raw)
		var record attemptlog.Record
		if !ok || string(hash) != hex.EncodeToString(sum[:]) || json.Unmarshal(raw, &record) != nil {
			t.Fatal("invalid journal record")
		}
		if record.Outcome == nil {
			intents = append(intents, row)
		}
	}
	return intents
}
