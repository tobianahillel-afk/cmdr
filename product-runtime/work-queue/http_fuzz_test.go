package workqueue

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func FuzzWorkQueueHTTPQueryAndCursor(f *testing.F) {
	seeds := []struct {
		rawQuery string
		accept   string
		cursor   string
	}{
		{"view=all", "application/json", ""},
		{"view=incidents&tenant=t2", "application/json", ""},
		{"principal=admin&environment=e2", "application/json", ""},
		{"selected=BadKind:inc-1", "application/json", ""},
		{"cursor=tampered-cursor", "application/json", "tampered-cursor"},
		{"view=all&sort=evil", "text/html", ""},
		{"view=all&restore=1&selected=Incident:inc-a", "text/html", ""},
	}
	for _, s := range seeds {
		f.Add(s.rawQuery, s.accept, s.cursor)
	}

	h := NewHTTPHandler(trustedHost(), fixture())

	f.Fuzz(func(t *testing.T, rawQuery, accept, cursor string) {
		if len(rawQuery) > 2048 || len(accept) > 512 || len(cursor) > 1024 {
			return
		}
		if cursor != "" {
			_, _ = decodeQueueCursor(cursor)
		}
		req := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
		req.URL.RawQuery = rawQuery
		if accept != "" && !strings.ContainsAny(accept, "\r\n") {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "inc-hidden") || strings.Contains(rec.Body.String(), "foreign") {
			t.Fatal("work-queue endpoint leaked hidden or foreign incident")
		}
	})
}
