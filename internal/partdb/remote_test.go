package partdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePrintLabels(t *testing.T) {
	for _, tc := range []struct {
		body string
		want PrintLabels
		err  string
	}{
		{`{"printer": "ql", "profile_id": 2, "element_type": "part", "element_ids": "1,5-7"}`, PrintLabels{"ql", 2, "part", "1,5-7"}, ""},
		{`{"profile_id": "3", "element_ids": [1, 2, "5-7"], "copies": 2}`, PrintLabels{"", 3, "", "1,2,5-7"}, ""},
		{`{"profile_id": 3, "element_ids": 32}`, PrintLabels{"", 3, "", "32"}, ""},
		{`{"profile_id": 3, "element_ids": " 1, 2 "}`, PrintLabels{"", 3, "", "1,2"}, ""},
		{`{"element_ids": "1"}`, PrintLabels{}, "profile_id"},
		{`{"profile_id": 0, "element_ids": "1"}`, PrintLabels{}, "profile_id"},
		{`{"profile_id": 2}`, PrintLabels{}, "element_ids: missing"},
		{`{"profile_id": 2, "element_ids": "1;DROP"}`, PrintLabels{}, "not a list"},
		{`{"profile_id": 2, "element_ids": [true]}`, PrintLabels{}, "not a number"},
		{`{"profile_id": 2, "element_ids": "1", "element_type": "project"}`, PrintLabels{}, "element_type"},
		{`[]`, PrintLabels{}, "invalid"},
	} {
		got, err := ParsePrintLabels([]byte(tc.body))
		switch {
		case tc.err == "" && (err != nil || got != tc.want):
			t.Errorf("%s: %+v %v", tc.body, got, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: error %v, want %q", tc.body, err, tc.err)
		}
	}
}

// The Remote Messenger client authenticates like every other call and lives under /remote-messenger/v1.
func TestRemoteMessengerUsesToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tcp_x" || r.URL.Path != "/remote-messenger/v1/clients/00000000-0000-4000-8000-000000000000" {
			t.Errorf("%s %s %v", r.Method, r.URL.Path, r.Header)
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer srv.Close()
	if ok, err := New(srv.URL, "tcp_x").HasRemoteMessenger(context.Background()); !ok || err != nil {
		t.Errorf("%v %v", ok, err)
	}
	if _, err := New("http://partdb.example.org", "tcp_x").HasRemoteMessenger(context.Background()); err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Errorf("token over plain http: %v", err)
	}
}
