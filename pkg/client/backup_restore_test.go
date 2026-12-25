package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// An external restore names the database in the instance it lands in beside
// the dump, so an instance holding several is restored into the one asked for.
func TestRestoreBackupDestinationNamesTheDatabase(t *testing.T) {
	var body map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/instances/d1/backup-destination/restore" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"job_name":"db-backup-d1-restore-x","status":"running"}`))
	}))
	defer server.Close()

	run, err := New(server.URL, "test-key").RestoreBackupDestination(context.Background(), "d1", "vikunja", "vikunja/latest.pgdump")
	if err != nil {
		t.Fatal(err)
	}
	if body["database"] != "vikunja" || body["object"] != "vikunja/latest.pgdump" {
		t.Errorf("body = %v, want the database and the object", body)
	}
	if run.JobName != "db-backup-d1-restore-x" {
		t.Errorf("run = %+v", run)
	}
}
