package ci

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOverviewReturnsStatusAndJobsInOneCall(t *testing.T) {
	s := newTestService(t, "")
	for _, sha := range []byte{'a', 'b', 'c'} {
		r := req("MyGame", KindCompile, sha)
		r.Platform = string(sha) // distinct keys, so nothing is superseded
		if _, _, err := s.Queue.Enqueue(r); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{Service: s}
	mux := http.NewServeMux()
	h.Register(mux, func(f http.HandlerFunc) http.HandlerFunc { return f })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/ci/overview?limit=2")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Status StatusView `json:"status"`
		Jobs   []JobView  `json:"jobs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.Status.Box != "box" || v.Status.Queued != 3 {
		t.Fatalf("status %+v", v.Status)
	}
	if len(v.Jobs) != 2 {
		t.Fatalf("limit not honoured: %d jobs", len(v.Jobs))
	}
	// Newest first, and queue positions still filled in: c was queued last.
	if v.Jobs[0].SHA[0] != 'c' || v.Jobs[0].Position != 3 || v.Jobs[1].Position != 2 {
		t.Fatalf("jobs %+v %+v", v.Jobs[0], v.Jobs[1])
	}
}
