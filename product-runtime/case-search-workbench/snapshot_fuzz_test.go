package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
)

func FuzzCaseSearchSnapshotAndQuery(f *testing.F) {
	validBytes, err := json.Marshal(testOwner())
	if err != nil {
		f.Fatalf("marshal testOwner: %v", err)
	}
	seeds := []struct {
		snapshot  []byte
		principal string
		caseID    string
		query     string
	}{
		{validBytes, "analyst-a", "case-a", "sensor"},
		{[]byte(`{"Principals":[],"Cases":[],"Entries":[],"Sources":[],"evil":true}`), "analyst-a", "case-a", "sensor"},
		{append(append([]byte(nil), validBytes...), []byte(`{}`)...), "analyst-a", "case-a", "sensor"},
		{validBytes, "analyst-b", "case-a", "sensor"},
		{validBytes, "analyst-a", "case-b", "sensor"},
		{validBytes, "analyst-a", "case-a", "sensor\x00"},
		{validBytes, "analyst-a", "case-a", strings.Repeat("a", 97)},
		{[]byte(`not-json`), "analyst-a", "case-a", "sensor"},
	}
	for _, s := range seeds {
		f.Add(s.snapshot, s.principal, s.caseID, s.query)
	}

	tmpDir := f.TempDir()

	f.Fuzz(func(t *testing.T, rawSnapshot []byte, principal, caseID, query string) {
		if len(rawSnapshot) > 256*1024 || len(principal) > 128 || len(caseID) > 128 || len(query) > 256 {
			return
		}
		snapPath := filepath.Join(tmpDir, "snapshot.json")
		if err := os.WriteFile(snapPath, rawSnapshot, 0600); err != nil {
			t.Fatalf("write temp snapshot: %v", err)
		}
		owner, snapErr := readSnapshot(snapPath)

		var strictDecode timeline.MemoryTimelineData
		dec := json.NewDecoder(bytes.NewReader(rawSnapshot))
		dec.DisallowUnknownFields()
		decodeErr := dec.Decode(&strictDecode)
		if decodeErr == nil {
			var trailing any
			if dec.Decode(&trailing) != io.EOF {
				decodeErr = io.ErrUnexpectedEOF
			}
		}
		if (snapErr == nil) != (decodeErr == nil) {
			t.Fatalf("readSnapshot error (%v) disagreed with strict JSON decode (%v)", snapErr, decodeErr)
		}
		if snapErr != nil {
			return
		}
		res, runErr := runCaseSearch(context.Background(), owner, searchOptions{
			Principal: principal,
			CaseID:    caseID,
			Query:     query,
			From:      "2026-10-01T10:00:00Z",
			To:        "2026-10-01T10:15:00Z",
		})
		if runErr == nil {
			encoded, err := json.Marshal(res)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			if strings.Contains(string(encoded), "DO-NOT-REVEAL-TOP-SECRET") {
				t.Fatal("case search leaked denied preview")
			}
		}
	})
}
