package record

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestFleetStateSurvivesAndUpgrades(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	if st, err := ReadFleet(path); err != nil || len(st.Deployments) != 0 {
		t.Fatalf("missing database: %+v, %v", st, err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("ReadFleet created the database")
	}

	// A database from before the fleet tables: reading leaves it as it is.
	db, _ := sql.Open("sqlite", path)
	if _, err := db.Exec(historySchema + "PRAGMA user_version = 1; INSERT INTO unit_events (unit, to_state, at) VALUES ('u', 'ready', 1);"); err != nil {
		t.Fatal(err)
	}
	if st, err := ReadFleet(path); err != nil || len(st.Deployments) != 0 {
		t.Fatalf("version 1: %+v, %v", st, err)
	}
	var v, events int
	if db.QueryRow("PRAGMA user_version").Scan(&v); v != 1 {
		t.Errorf("ReadFleet upgraded the database to version %d", v)
	}
	db.Close()

	f, err := OpenFleet(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.SaveDeployment(Deployment{Unit: "a", EndpointName: "rsp-a"})) // creation started
	must(f.SaveDeployment(Deployment{Unit: "a", EndpointName: "rsp-a", EndpointID: "ep1", SpecHash: "h", Image: "img", Version: 3}))
	must(f.SaveDeployment(Deployment{Unit: "b", EndpointName: "rsp-b"}))
	must(f.SaveDeployment(Deployment{Unit: "c", EndpointName: "rsp-c", EndpointID: "ep3"}))
	must(f.DeleteDeployment("c"))
	must(f.SaveSecret(FleetSecret{Name: "s", ID: "s1", Fingerprint: "f1"}))
	must(f.SaveSecret(FleetSecret{Name: "s", ID: "s1", Fingerprint: "f2"}))
	if err := f.db.QueryRow("SELECT count(*) FROM unit_events").Scan(&events); err != nil || events != 1 {
		t.Errorf("history after the upgrade: %d rows, %v", events, err)
	}
	must(f.Close())

	st, err := ReadFleet(path)
	must(err)
	a := st.Deployments["a"]
	if len(st.Deployments) != 2 || a.EndpointID != "ep1" || a.SpecHash != "h" || a.Image != "img" || a.Version != 3 || a.CreatedAt.IsZero() ||
		st.Deployments["b"].EndpointID != "" || st.Secrets["s"].Fingerprint != "f2" {
		t.Errorf("state = %+v", st)
	}
	// The gateway writes history to the same file.
	s, err := Open(path)
	must(err)
	must(s.Close())
}
