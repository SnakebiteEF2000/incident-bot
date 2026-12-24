package metrics

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValue(t *testing.T) {
	status, reply := http.StatusOK, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" || r.FormValue("query") != "a + b" {
			t.Errorf("%s %q", r.URL.Path, r.FormValue("query"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()
	c := New(server.URL + "/")
	for _, test := range []struct {
		reply string
		want  float64
		ok    bool
	}{
		{`{"data": {"resultType": "vector", "result": [{"value": [1, "2.5"]}]}}`, 2.5, true},
		{`{"data": {"resultType": "scalar", "result": [1, "3"]}}`, 3, true},
		{`{"data": {"resultType": "vector", "result": [{"value": [1, "1"]}, {"value": [1, "2"]}]}}`, 0, false},
		{`oops`, 0, false},
	} {
		reply = test.reply
		if got, err := c.Value(t.Context(), "a + b"); got != test.want || (err == nil) != test.ok {
			t.Errorf("%s: %f, %v", test.reply, got, err)
		}
	}
	reply = `{"data": {"resultType": "vector", "result": []}}`
	if _, err := c.Value(t.Context(), "a + b"); !errors.Is(err, ErrNoData) {
		t.Errorf("%v", err)
	}
	status = http.StatusBadRequest
	if _, err := c.Value(t.Context(), "a + b"); err == nil {
		t.Error("HTTP 400 is not an error")
	}
}
