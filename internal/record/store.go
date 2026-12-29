package record

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // pure Go, so the gateway stays one static binary
)

const (
	queueSize  = 4096 // rows waiting for the writer; beyond this they are dropped
	batchSize  = 256  // write early once this many rows are waiting
	maxBacklog = 8192 // rows kept for a retry while the database cannot be written
	flushEvery = time.Second
)

const schemaVersion = 2

// migrations[i] takes the database from version i to i+1. Times are Unix
// milliseconds in UTC.
var migrations = [schemaVersion]string{historySchema, fleetSchema}

const historySchema = `
CREATE TABLE requests (
	id                  TEXT PRIMARY KEY,
	key_label           TEXT NOT NULL,
	model               TEXT,
	requested_model     TEXT,
	unit                TEXT,
	worker_id           TEXT,
	format              TEXT NOT NULL,
	path                TEXT NOT NULL,
	stream              INTEGER NOT NULL,
	cold_start          INTEGER NOT NULL,
	received_at         INTEGER NOT NULL,
	forwarded_at        INTEGER,
	first_byte_at       INTEGER,
	finished_at         INTEGER NOT NULL,
	http_status         INTEGER,
	input_tokens        INTEGER,
	cached_input_tokens INTEGER,
	output_tokens       INTEGER,
	status              TEXT NOT NULL,
	error               TEXT
);
CREATE INDEX requests_received_at ON requests (received_at);
CREATE TABLE unit_events (
	id         INTEGER PRIMARY KEY,
	unit       TEXT NOT NULL,
	worker_id  TEXT,
	from_state TEXT,
	to_state   TEXT NOT NULL,
	at         INTEGER NOT NULL,
	detail     TEXT
);
CREATE INDEX unit_events_unit_at ON unit_events (unit, at);
`

// Store is the SQLite Recorder. Create it with Open and Close it on shutdown,
// or the last second of history is lost.
type Store struct {
	db        *sql.DB
	queue     chan any // Request or UnitEvent
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	dropped   atomic.Int64
}

// Open opens or creates the database at path and starts its writer.
func Open(path string) (*Store, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, queue: make(chan any, queueSize), quit: make(chan struct{}), done: make(chan struct{})}
	go s.run()
	return s, nil
}

// openDB opens or creates the database at path and brings its schema up to date.
func openDB(path string) (*sql.DB, error) {
	db, err := connect(path) // checks the path; nothing is opened yet
	if err != nil {
		return nil, err
	}
	// Create the file ourselves: SQLite would make it readable by everyone.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	f.Close()
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return db, nil
}

func connect(path string) (*sql.DB, error) {
	if strings.Contains(path, "?") {
		return nil, fmt.Errorf("database path %q must not contain '?'", path)
	}
	// WAL lets other processes read the history while the gateway writes it.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func version(db *sql.DB) (int, error) {
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return 0, err
	}
	if v < 0 || v > schemaVersion {
		return 0, fmt.Errorf("schema version %d is not one this gateway knows (up to %d)", v, schemaVersion)
	}
	return v, nil
}

func migrate(db *sql.DB) error {
	v, err := version(db)
	if err != nil {
		return err
	}
	for ; v < schemaVersion; v++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[v] + fmt.Sprintf("PRAGMA user_version = %d;", v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Request implements Recorder.
func (s *Store) Request(r Request) { s.add(r) }

// UnitEvent implements Recorder.
func (s *Store) UnitEvent(e UnitEvent) { s.add(e) }

func (s *Store) add(row any) {
	select {
	case s.queue <- row:
	default:
		s.dropped.Add(1) // losing history is better than holding up a request
	}
}

// Close writes everything recorded so far and closes the database.
func (s *Store) Close() error {
	s.closeOnce.Do(func() { close(s.quit) })
	<-s.done
	return s.db.Close()
}

func (s *Store) run() {
	defer close(s.done)
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	var batch []any
	failing := false // after a failed write, retry on the tick rather than on every row
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := s.write(batch); err != nil {
			if !failing {
				log.Printf("record: writing history failed, will retry: %v", err)
			}
			failing = true
			if len(batch) >= maxBacklog {
				s.dropped.Add(int64(len(batch)))
				batch = nil
			}
			return
		}
		batch, failing = batch[:0], false
	}
	for {
		select {
		case row := <-s.queue:
			batch = append(batch, row)
			if len(batch) >= batchSize && !failing {
				flush()
			}
		case <-tick.C:
			flush()
			s.reportDropped()
		case <-s.quit:
			for {
				select {
				case row := <-s.queue:
					batch = append(batch, row)
					continue
				default:
				}
				break
			}
			flush()
			if failing {
				s.dropped.Add(int64(len(batch)))
			}
			s.reportDropped()
			return
		}
	}
}

func (s *Store) reportDropped() {
	if n := s.dropped.Swap(0); n > 0 {
		log.Printf("record: %d history rows were dropped", n)
	}
}

func (s *Store) write(batch []any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, row := range batch {
		switch r := row.(type) {
		case Request:
			_, err = tx.Exec(`INSERT OR IGNORE INTO requests (id, key_label, model, requested_model, unit, worker_id, format, path,
				stream, cold_start, received_at, forwarded_at, first_byte_at, finished_at, http_status,
				input_tokens, cached_input_tokens, output_tokens, status, error)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				r.ID, r.KeyLabel, orNull(r.Model), orNull(r.RequestedModel), orNull(r.Unit), orNull(r.WorkerID), r.Format, r.Path,
				r.Stream, r.ColdStart, millis(r.ReceivedAt), millis(r.ForwardedAt), millis(r.FirstByteAt), millis(r.FinishedAt), orNull(r.HTTPStatus),
				r.InputTokens, r.CachedInputTokens, r.OutputTokens, string(r.Status), orNull(r.Error))
		case UnitEvent:
			_, err = tx.Exec(`INSERT INTO unit_events (unit, worker_id, from_state, to_state, at, detail) VALUES (?,?,?,?,?,?)`,
				r.Unit, orNull(r.WorkerID), orNull(r.From), r.To, millis(r.At), orNull(r.Detail))
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// orNull stores a zero value as NULL.
func orNull[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

func millis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}
