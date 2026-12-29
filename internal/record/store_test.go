package record

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreKeepsHistoryAcrossRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	at := time.UnixMilli(1_800_000_000_123)
	in := int64(12)
	for i := 0; i < 2; i++ { // the second round reopens an existing database
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		// More than one batch, closed at once: nothing may be left behind.
		for j := 0; j < 600; j++ {
			s.Request(Request{ID: fmt.Sprintf("r%d-%d", i, j), Format: "openai", ReceivedAt: at, FinishedAt: at, InputTokens: &in, Status: Completed})
		}
		s.UnitEvent(UnitEvent{Unit: "u", To: "waking", At: at})
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s.Request(Request{ID: "late"}) // must not panic or block
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n, events int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM requests), (SELECT count(*) FROM unit_events)`).Scan(&n, &events); err != nil || n != 1200 || events != 2 {
		t.Errorf("requests %d events %d err %v, want 1200 and 2", n, events, err)
	}
	var received, input int64
	var output, forwarded, errText sql.NullString
	err = db.QueryRow(`SELECT received_at, input_tokens, output_tokens, forwarded_at, error FROM requests LIMIT 1`).Scan(&received, &input, &output, &forwarded, &errText)
	if err != nil || received != at.UnixMilli() || input != 12 || output.Valid || forwarded.Valid || errText.Valid {
		t.Errorf("received %d input %d output %v forwarded %v error %v err %v", received, input, output, forwarded, errText, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v err %v, want 0600", st.Mode(), err)
	}
}

func TestOpenRefusesANewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, _ := sql.Open("sqlite", path)
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if s, err := Open(path); err == nil {
		s.Close()
		t.Error("opened a database from a newer gateway")
	}
}

// A database that cannot be written must not hold up the caller, and rows are
// kept until it recovers.
func TestWritesAreRetriedAndNeverBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("ALTER TABLE unit_events RENAME TO hidden"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := 0; i < 300; i++ { // over one batch, so the first write fails at once
		s.UnitEvent(UnitEvent{Unit: "u", To: "ready", At: start})
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("recording took %s", d)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := s.db.Exec("ALTER TABLE hidden RENAME TO unit_events"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM unit_events").Scan(&n); err != nil || n != 300 {
		t.Errorf("events %d err %v, want 300", n, err)
	}
}
