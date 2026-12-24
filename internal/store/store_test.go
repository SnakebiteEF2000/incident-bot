package store

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const state = `{"last_id": 3, "incidents": {}, "silences": null}`

func TestFile(t *testing.T) {
	f := File(filepath.Join(t.TempDir(), "state.json"))
	if s, err := f.Load(t.Context()); err != nil || s.LastID != 0 {
		t.Fatalf("new file: %+v, %v", s, err)
	}
	if err := f.Save(t.Context(), []byte(state)); err != nil {
		t.Fatal(err)
	}
	if s, err := f.Load(t.Context()); err != nil || s.LastID != 3 {
		t.Errorf("%+v, %v", s, err)
	}
	if err := f.Save(t.Context(), []byte("{")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Load(t.Context()); err == nil {
		t.Error("a damaged file must not silently become an empty state")
	}
}

// api is a Kubernetes API server with room for one ConfigMap.
type api struct {
	t       *testing.T
	exists  bool
	data    map[string]string
	creates int
	denied  bool
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const collection = "/api/v1/namespaces/monitoring/configmaps"
	if a.denied || r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var sent struct {
		Data map[string]string `json:"data"`
	}
	_ = json.Unmarshal(body, &sent)
	switch key := r.Method + " " + r.URL.Path; {
	case key == "POST "+collection:
		a.exists, a.data = true, sent.Data
		a.creates++
		w.WriteHeader(http.StatusCreated)
	case r.URL.Path != collection+"/bot-state":
		a.t.Errorf("unexpected: %s", key)
	case !a.exists:
		http.NotFound(w, r)
	case r.Method == http.MethodPatch:
		if got := r.Header.Get("Content-Type"); got != "application/merge-patch+json" {
			a.t.Errorf("patch as %s", got)
		}
		a.data = sent.Data
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"data": a.data})
	}
}

func TestConfigMap(t *testing.T) {
	a := &api{t: t}
	server := httptest.NewTLSServer(a)
	defer server.Close()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for name, content := range map[string][]byte{"namespace": []byte("monitoring"), "token": []byte("tok\n"), "ca.crt": ca} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := newConfigMap("bot-state", server.URL, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := c.Load(t.Context()); err != nil || s.LastID != 0 {
		t.Fatalf("nothing stored yet: %+v, %v", s, err)
	}
	for range 2 { // creates it, then changes it
		if err := c.Save(t.Context(), []byte(state)); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := c.Load(t.Context()); err != nil || s.LastID != 3 || a.creates != 1 {
		t.Errorf("%+v, %v, created %d times", s, err, a.creates)
	}
	a.denied = true
	if _, err := c.Load(t.Context()); err == nil {
		t.Error("an error must not look like an empty state")
	}
	if err := c.Save(t.Context(), []byte(state)); err == nil {
		t.Error("a failed save is not reported")
	}
}
