package store

import (
	"database/sql"
	"maps"
	"path/filepath"
	"testing"
)

// A repository has priority 3 until it's set, and keeps what was set through
// a sync and a rename, but not a move to another account.
func TestRepoPriority(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	upsert := func(account int64, name string) {
		t.Helper()
		if err := st.UpsertRepo(1, 10, account, name, true); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int, others map[RepoTarget]int) {
		t.Helper()
		r, err := st.GetRepo(1)
		if err != nil || r.Priority != want {
			t.Errorf("repository %+v (%v), want priority %d", r, err, want)
		}
		if got, err := st.RepoPriorities(); err != nil || !maps.Equal(got, others) {
			t.Errorf("RepoPriorities = %v, %v; want %v", got, err, others)
		}
	}
	upsert(500, "acme/web")
	check(3, nil)
	for _, p := range []int{MinRepoPriority, MaxRepoPriority} {
		if err := st.SetRepoPriority(1, p); err != nil {
			t.Errorf("priority %d refused: %v", p, err)
		}
	}
	for _, p := range []int{-1, 0, 11} {
		if err := st.SetRepoPriority(1, p); err == nil {
			t.Errorf("priority %d accepted", p)
		}
	}
	check(10, map[RepoTarget]int{{"acme/web", 500}: 10})
	upsert(500, "acme/web")
	check(10, map[RepoTarget]int{{"acme/web", 500}: 10})
	upsert(500, "acme/site")
	check(10, map[RepoTarget]int{{"acme/site", 500}: 10})
	upsert(600, "beta/site")
	check(3, nil)
}

// The repositories of a database from before priorities get the default.
func TestRepoPriorityOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema + `; INSERT INTO repos(id, installation_id, full_name) VALUES(1, 10, 'acme/web')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if r, err := st.GetRepo(1); err != nil || r == nil || r.Priority != DefaultRepoPriority {
		t.Errorf("repository after the upgrade: %+v, %v", r, err)
	}
}
