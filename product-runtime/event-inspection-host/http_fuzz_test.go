package inspectionhost

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fuzzDenySessions struct{ calls int }

func (s *fuzzDenySessions) ResolveInspectionSession(r *http.Request) (context.Context, Session, error) {
	s.calls++
	return r.Context(), Session{}, errors.New("unauthenticated")
}

type fuzzPanicSearch struct{ calls int }

func (s *fuzzPanicSearch) CanInspectSearchResult(context.Context, Session, Request) (bool, error) {
	s.calls++
	return false, nil
}
func (s *fuzzPanicSearch) CanDraftPivot(context.Context, Session, Request, string, string) (bool, error) {
	s.calls++
	return false, nil
}

type fuzzEventOwner struct{ calls int }

func (e *fuzzEventOwner) ReadAuthorizedInspectionEvent(context.Context, Session, Request) (AuthorizedEvent, error) {
	e.calls++
	return AuthorizedEvent{}, errors.New("denied")
}

func FuzzEventInspectionHostHTTPParser(f *testing.F) {
	seeds := []struct {
		route       string
		contentType string
		body        []byte
	}{
		{route, "application/json", []byte(`{"tenantRef":"tenant-a","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr"}`)},
		{route, "application/json", []byte(`{"tenantRef":"tenant-a","isAdmin":true}`)},
		{route, "application/json", []byte(`{"tenantRef":"tenant-a"}{}`)},
		{route, "application/json", bytes.Repeat([]byte("a"), maxRequestBytes+1)},
		{route, "text/plain", []byte(`{"tenantRef":"tenant-a"}`)},
		{pivotRoute, "application/json", []byte(`{"tenantRef":"tenant-a","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr","field":"__proto__","value":"x","valuePresent":true}`)},
		{pivotRoute, "application/json", []byte(`{"tenantRef":"*","environmentRef":"prod","eventRef":"event-1","jobId":"job-1","runId":"run-1","correlationId":"corr-1","sourceHint":"edr","field":"source.ip","value":"1.2.3.4","valuePresent":true}`)},
	}
	for _, s := range seeds {
		f.Add(s.route, s.contentType, s.body)
	}

	f.Fuzz(func(t *testing.T, path, contentType string, body []byte) {
		if len(path) > 256 || len(contentType) > 256 || len(body) > maxRequestBytes+1024 {
			return
		}
		searchOwner := &fuzzPanicSearch{}
		eventOwner := &fuzzEventOwner{}
		h, err := NewHandlerWithPivotAuthorizer(&fuzzDenySessions{}, searchOwner, eventOwner, searchOwner)
		if err != nil {
			t.Fatalf("NewHandlerWithPivotAuthorizer: %v", err)
		}
		targetPath := route
		if path == pivotRoute {
			targetPath = pivotRoute
		}
		req := httptest.NewRequest(http.MethodPost, targetPath, bytes.NewReader(body))
		if contentType != "" && !strings.ContainsAny(contentType, "\r\n") {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code == http.StatusOK {
			t.Fatalf("unauthenticated/fuzzed request unexpectedly returned 200")
		}
		if searchOwner.calls != 0 || eventOwner.calls != 0 {
			t.Fatalf("owner authorities called on unauthenticated request: search=%d event=%d", searchOwner.calls, eventOwner.calls)
		}
		if body := strings.TrimSpace(rec.Body.String()); body != `{"error":"request-unavailable"}` {
			t.Fatalf("unexpected error body: %q", body)
		}
	})
}
