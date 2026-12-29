package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

// fakeSubjectStore answers an empty export and one action.
type fakeSubjectStore struct{}

func (fakeSubjectStore) ExportSubject(context.Context, uuid.UUID) (pool.SubjectExport, []string, error) {
	return pool.SubjectExport{Allocations: []pool.SubjectAllocation{}, RoomEvents: []pool.SubjectRoomEvent{}}, nil, nil
}

func (fakeSubjectStore) EraseSubject(context.Context, uuid.UUID) ([]pool.SubjectAction, error) {
	return []pool.SubjectAction{{Table: "allocation", Rule: "anonymised"}}, nil
}

func TestSubjectRoutesFollowTheContract(t *testing.T) {
	h := newMatchHarness(t, &fakeMatchStore{})
	id := "0b7e0000-0000-4000-8000-0000000000aa"

	status, body := h.do(t, http.MethodGet, "/internal/allocator/subjects/"+id, servicekey.RoleSession, "")
	var exp struct {
		SchemaVersion int    `json:"schema_version"`
		Service       string `json:"service"`
		PlayerID      string `json:"player_id"`
		Data          struct {
			Allocations []any `json:"allocations"`
			RoomEvents  []any `json:"room_events"`
		} `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal([]byte(body), &exp) != nil || exp.Service != "allocator" ||
		exp.PlayerID != id || exp.Data.Allocations == nil || exp.Data.RoomEvents == nil {
		t.Fatalf("export = %d %s", status, body)
	}

	status, body = h.do(t, http.MethodDelete, "/internal/allocator/subjects/"+id, servicekey.RoleSession, "")
	if status != http.StatusOK || !json.Valid([]byte(body)) {
		t.Fatalf("erase = %d %s", status, body)
	}

	if status, _ := h.do(t, http.MethodGet, "/internal/allocator/subjects/not-a-uuid", servicekey.RoleSession, ""); status != http.StatusBadRequest {
		t.Fatalf("malformed id = %d, want 400", status)
	}
	if status, _ := h.do(t, http.MethodDelete, "/internal/allocator/subjects/"+id, servicekey.RoleMatchmaker, ""); status != http.StatusForbidden {
		t.Fatalf("matchmaker key = %d, want 403", status)
	}
}
