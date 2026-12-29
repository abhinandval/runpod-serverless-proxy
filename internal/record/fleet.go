package record

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

const fleetSchema = `
CREATE TABLE fleet (
	unit          TEXT PRIMARY KEY,
	endpoint_name TEXT NOT NULL,
	endpoint_id   TEXT,
	spec_hash     TEXT,
	image         TEXT,
	version       INTEGER,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL
);
CREATE TABLE fleet_secrets (
	name        TEXT PRIMARY KEY,
	secret_id   TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	updated_at  INTEGER NOT NULL
);
`

// Deployment is the endpoint the fleet commands created for a unit. Without an
// EndpointID its creation was started but the outcome is not known.
type Deployment struct {
	Unit         string
	EndpointName string
	EndpointID   string
	SpecHash     string // of the settings last applied
	Image        string
	Version      int // RunPod's configuration version after the last apply
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// FleetSecret is an account secret the fleet commands created. RunPod never
// returns a value, so a fingerprint tells whether ours has changed since.
type FleetSecret struct {
	Name        string
	ID          string
	Fingerprint string
}

// FleetState is everything the fleet commands remember.
type FleetState struct {
	Deployments map[string]Deployment  // by unit
	Secrets     map[string]FleetSecret // by name
}

// ReadFleet returns the fleet state in the database at path without creating or
// upgrading it. A database that has none yet gives an empty state.
func ReadFleet(path string) (FleetState, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return emptyFleet(), nil
	}
	db, err := connect(path)
	if err != nil {
		return FleetState{}, err
	}
	defer db.Close()
	v, err := version(db)
	if err != nil {
		return FleetState{}, fmt.Errorf("database %s: %w", path, err)
	}
	if v < 2 { // the fleet tables came with version 2
		return emptyFleet(), nil
	}
	return (&Fleet{db: db}).State()
}

func emptyFleet() FleetState {
	return FleetState{Deployments: map[string]Deployment{}, Secrets: map[string]FleetSecret{}}
}

// Fleet stores the fleet state. Unlike history, every write is on disk when the
// call returns: a lost endpoint id would leave a billable endpoint nobody owns.
type Fleet struct{ db *sql.DB }

// OpenFleet opens or creates the database at path for writing fleet state.
func OpenFleet(path string) (*Fleet, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec("PRAGMA synchronous = FULL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return &Fleet{db: db}, nil
}

// Close closes the database.
func (f *Fleet) Close() error { return f.db.Close() }

// State reads the whole fleet state.
func (f *Fleet) State() (FleetState, error) {
	st := emptyFleet()
	rows, err := f.db.Query(`SELECT unit, endpoint_name, coalesce(endpoint_id, ''), coalesce(spec_hash, ''), coalesce(image, ''),
		coalesce(version, 0), created_at, updated_at FROM fleet`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var d Deployment
		var created, updated int64
		if err := rows.Scan(&d.Unit, &d.EndpointName, &d.EndpointID, &d.SpecHash, &d.Image, &d.Version, &created, &updated); err != nil {
			return st, err
		}
		d.CreatedAt, d.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
		st.Deployments[d.Unit] = d
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	rows.Close()
	secrets, err := f.db.Query(`SELECT name, secret_id, fingerprint FROM fleet_secrets`)
	if err != nil {
		return st, err
	}
	defer secrets.Close()
	for secrets.Next() {
		var s FleetSecret
		if err := secrets.Scan(&s.Name, &s.ID, &s.Fingerprint); err != nil {
			return st, err
		}
		st.Secrets[s.Name] = s
	}
	return st, secrets.Err()
}

// SaveDeployment adds or replaces the unit's row. The creation time of an
// existing row is kept.
func (f *Fleet) SaveDeployment(d Deployment) error {
	now := time.Now().UnixMilli()
	_, err := f.db.Exec(`INSERT INTO fleet (unit, endpoint_name, endpoint_id, spec_hash, image, version, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT (unit) DO UPDATE SET endpoint_name = excluded.endpoint_name, endpoint_id = excluded.endpoint_id,
			spec_hash = excluded.spec_hash, image = excluded.image, version = excluded.version, updated_at = excluded.updated_at`,
		d.Unit, d.EndpointName, orNull(d.EndpointID), orNull(d.SpecHash), orNull(d.Image), orNull(d.Version), now, now)
	return err
}

// DeleteDeployment forgets the unit's endpoint.
func (f *Fleet) DeleteDeployment(unit string) error {
	_, err := f.db.Exec(`DELETE FROM fleet WHERE unit = ?`, unit)
	return err
}

// SaveSecret adds or replaces a secret's row.
func (f *Fleet) SaveSecret(s FleetSecret) error {
	_, err := f.db.Exec(`INSERT OR REPLACE INTO fleet_secrets (name, secret_id, fingerprint, updated_at) VALUES (?,?,?,?)`,
		s.Name, s.ID, s.Fingerprint, time.Now().UnixMilli())
	return err
}
