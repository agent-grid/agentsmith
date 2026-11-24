package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// A rename from the dashboard writes exactly one machine_rename audit row in
// the same transaction: actor, machine id, the old and new display names as
// data. The same name again, and a rename of a missing or revoked machine,
// write none.
func TestRenameMachineAudited(t *testing.T) {
	e := newTestEnv(t)
	er := e.mustEnroll()
	other := e.mustEnroll()
	e.login()
	if _, err := e.st.DB.Exec(`UPDATE machines SET display_name = 'build-1' WHERE id = ?`, er.MachineID); err != nil {
		t.Fatal(err)
	}
	type row struct{ actor, machine, detail string }
	rows := func() []row {
		t.Helper()
		rs, err := e.st.DB.Query(`SELECT actor, machine_id, detail_json FROM audit_log WHERE action = 'machine_rename' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.actor, &r.machine, &r.detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}

	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/machines/"+er.MachineID, api.MachinePatch{DisplayName: "build-1 (renamed)"})
	got := rows()
	if len(got) != 1 || got[0].actor != "dashboard" || got[0].machine != er.MachineID {
		t.Fatalf("audit rows: %+v", got)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(got[0].detail), &d); err != nil {
		t.Fatal(err)
	}
	if d["old_name"] != "build-1" || d["new_name"] != "build-1 (renamed)" || d["ip"] == nil {
		t.Fatalf("detail: %s", got[0].detail)
	}

	// The same name again: no change, no row.
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/machines/"+er.MachineID, api.MachinePatch{DisplayName: "build-1 (renamed)"})
	// A missing machine and a revoked one: 404, no row.
	e.mustStatus(http.StatusNotFound, "PATCH", "/api/ui/machines/m_missing", api.MachinePatch{DisplayName: "build-2"})
	e.mustStatus(http.StatusNoContent, "POST", "/api/ui/machines/"+other.MachineID+"/revoke", api.MachineRevoke{Force: true})
	e.mustStatus(http.StatusNotFound, "PATCH", "/api/ui/machines/"+other.MachineID, api.MachinePatch{DisplayName: "build-2"})
	if n := len(rows()); n != 1 {
		t.Fatalf("%d machine_rename rows, want 1", n)
	}
}
