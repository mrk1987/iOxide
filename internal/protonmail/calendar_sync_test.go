package protonmail

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-ical"
)

// syncServer answers every events/sync request with a fixed body.
func syncServer(t *testing.T, body string) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /calendar/v1/cal1/events/sync", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Client{RootURL: srv.URL, AppVersion: "test"}
}

func TestDeleteCalendarEvent(t *testing.T) {
	tests := []struct {
		name, body string
		wantCode   int // 0 means success
	}{
		{"confirmed", `{"Code":1001,"Responses":[{"Index":0,"Response":{"Code":1000}}]}`, 0},
		{"confirmed with multi-response code", `{"Code":1001,"Responses":[{"Index":0,"Response":{"Code":1001}}]}`, 0},
		{"no entry in the response", `{"Code":1001,"Responses":[]}`, 0},
		{"no entry with OK code", `{"Code":1000}`, 0},
		{"already deleted", `{"Code":1001,"Responses":[{"Index":0,"Response":{"Code":2501,"Error":"Event does not exist"}}]}`, 0},
		{"rejected", `{"Code":1001,"Responses":[{"Index":0,"Response":{"Code":2011,"Error":"Not allowed"}}]}`, 2011},
		{"rejected without error text", `{"Code":1001,"Responses":[{"Index":0,"Response":{"Code":2011}}]}`, 2011},
		{"request failed", `{"Code":2501,"Error":"Calendar does not exist"}`, 2501},
		{"request failed without error text", `{"Code":2501}`, 2501},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := syncServer(t, tt.body).DeleteCalendarEvent("cal1", "ev1")
			if tt.wantCode == 0 {
				if err != nil {
					t.Fatalf("DeleteCalendarEvent: %v", err)
				}
				return
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Code != tt.wantCode {
				t.Fatalf("DeleteCalendarEvent = %v, want Proton code %d", err, tt.wantCode)
			}
		})
	}
}

// Only deletes may go unanswered: a create or update without its stored event
// must still fail, also when it is batched with a delete.
func TestSyncResultsRequiresStoredEvents(t *testing.T) {
	stored := syncEntryResponse{Index: 0}
	stored.Response.Event = &CalendarEvent{ID: "ev1"}
	gone := syncEntryResponse{Index: 0}
	gone.Response.Code = codeEventGone
	gone.Response.RawAPIError = &RawAPIError{Message: "Event does not exist"}

	write := EventWrite{ID: "ev1", Event: &ical.Event{}}
	writes := []EventWrite{write, {ID: "ev2"}}

	results, err := syncResults(writes, 1001, []syncEntryResponse{stored})
	if err != nil {
		t.Fatalf("write answered, delete unanswered: %v", err)
	}
	if len(results) != 2 || results[0] == nil || results[0].ID != "ev1" || results[1] != nil {
		t.Errorf("results = %v, want the stored event and nil", results)
	}

	for name, tt := range map[string]struct {
		responses []syncEntryResponse
		want      string
	}{
		"unanswered":   {nil, "no response for entry 0"},
		"no event":     {[]syncEntryResponse{{Index: 0}}, "no event in response"},
		"event gone":   {[]syncEntryResponse{gone}, "rejected entry 0"},
		"out of range": {[]syncEntryResponse{stored, {Index: 2}}, "unknown entry 2"},
	} {
		if _, err := syncResults(writes, 1001, tt.responses); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, tt.want)
		}
	}
}
