package investigationtimeline

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func FuzzTimelineHTTPQueryAndAcceptParsing(f *testing.F) {
	seeds := []struct {
		accept   string
		rawQuery string
		method   string
	}{
		{"text/html;q=0", "case_id=case-one&limit=50&offset=0", http.MethodGet},
		{"text/html;q=1.5", "case_id=case-one&tenant=evil", http.MethodGet},
		{"application/json", "case_id=case-one&from=bad", http.MethodGet},
		{"text/html,application/xhtml+xml", "case_id=*&permission=allow", http.MethodGet},
		{"text/html", "case_id=case-one&origin_incident=inc-1&origin_view=detail", http.MethodGet},
		{"text/html", "case_id=case-one&kind=observed&q=sensor", http.MethodPost},
		{"", "case_id=case-one&case_id=case-two", http.MethodGet},
	}
	for _, s := range seeds {
		f.Add(s.accept, s.rawQuery, s.method)
	}

	handlers, err := NewMemoryCaseTimelineHTTPHandlers(func(r *http.Request) (string, error) {
		if r.Header.Get("Authorization") == "Bearer analyst" {
			return "analyst", nil
		}
		return "", http.ErrNoCookie
	}, MemoryTimelineData{
		Principals: []MemoryTimelinePrincipal{
			{ID: "analyst", Tenant: "tenant-a", Environment: "prod"},
		},
		Cases: []MemoryTimelineCase{
			{ID: "case-one", Tenant: "tenant-a", Environment: "prod", Readers: []string{"analyst"}, EntryIDs: []string{"entry-1"}},
		},
		Entries: []MemoryTimelineEntry{
			{
				CaseID:  "case-one",
				Readers: []string{"analyst"},
				Value: Entry{
					ID: "entry-1", Tenant: "tenant-a", Kind: "observed",
					SourceTime: "2026-10-01T10:00:00Z", Timezone: "+00:00",
					SourceRef: "src-1", Provenance: "sensor", Version: 1, SourcePermission: "allow",
				},
			},
		},
		Sources: []MemoryTimelineSource{
			{
				Identity: SourceOwnerIdentity{
					Reference: "src-1", ObjectID: "obj-1", Kind: "telemetry-event",
					Tenant: "tenant-a", Environment: "prod", CaseID: "case-one",
				},
				Readers: []string{"analyst"},
				Preview: "CONFIDENTIAL-PREVIEW",
			},
		},
	})
	if err != nil {
		f.Fatalf("setup handlers: %v", err)
	}

	f.Fuzz(func(t *testing.T, accept, rawQuery, method string) {
		if len(accept) > 2048 || len(rawQuery) > 2048 || len(method) > 32 {
			return
		}
		if strings.Contains(accept, "q=0") && strings.Contains(strings.ToLower(accept), "text/html") {
			// Verify exact q=0 behavior when the first media range is text/html;q=0.
			first := strings.TrimSpace(strings.SplitN(accept, ",", 2)[0])
			if strings.HasPrefix(strings.ToLower(first), "text/html") && strings.Contains(strings.ToLower(first), "q=0") {
				if wantsTimelineHTML(accept) {
					t.Fatalf("wantsTimelineHTML selected HTML for q=0: %q", accept)
				}
				if acceptsSourcePreviewHTML(accept) {
					t.Fatalf("acceptsSourcePreviewHTML selected HTML for q=0: %q", accept)
				}
			}
		} else {
			_ = wantsTimelineHTML(accept)
			_ = acceptsSourcePreviewHTML(accept)
		}

		if values, parseErr := url.ParseQuery(rawQuery); parseErr == nil {
			_, _ = parseTimelineReadSelection(values)
			_, _, _ = extractIncidentReturn(values)
		}

		m := http.MethodGet
		switch strings.ToUpper(strings.TrimSpace(method)) {
		case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
			m = strings.ToUpper(strings.TrimSpace(method))
		}
		req := httptest.NewRequest(m, "/case-timeline", nil)
		req.URL.RawQuery = rawQuery
		if accept != "" && !strings.ContainsAny(accept, "\r\n") {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		handlers.Timeline.ServeHTTP(rec, req)

		if m != http.MethodGet && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("non-GET method %q returned %d", m, rec.Code)
		}
		if rec.Code == http.StatusOK {
			t.Fatalf("unauthenticated request unexpectedly returned 200 for query %q", rawQuery)
		}
		if strings.Contains(rec.Body.String(), "CONFIDENTIAL-PREVIEW") {
			t.Fatal("timeline endpoint leaked confidential source preview")
		}
	})
}
