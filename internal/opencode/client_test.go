package opencode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testService(url string) *ServiceInfo {
	return &ServiceInfo{
		ID:       "svc-test",
		Version:  "2.5.1",
		URL:      url,
		PID:      1234,
		Password: "test-password",
	}
}

func TestLoadServiceFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service.json")
	svc := map[string]any{
		"id":       "abc",
		"version":  "2.5.1",
		"url":      "http://127.0.0.1:1234",
		"pid":      99,
		"password": "pw",
	}
	data, _ := json.Marshal(svc)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write service file: %v", err)
	}
	t.Setenv(ServiceFileEnv, path)

	got, err := LoadService()
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	if got.URL != "http://127.0.0.1:1234" || got.Password != "pw" || got.ID != "abc" {
		t.Errorf("unexpected service: %+v", got)
	}
}

func TestLoadServiceErrors(t *testing.T) {
	dir := t.TempDir()

	// Missing file
	t.Setenv(ServiceFileEnv, filepath.Join(dir, "missing.json"))
	if _, err := LoadService(); err == nil {
		t.Error("expected error for missing service file")
	}

	// Invalid JSON
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte("{not json"), 0644)
	t.Setenv(ServiceFileEnv, bad)
	if _, err := LoadService(); err == nil {
		t.Error("expected error for invalid JSON")
	}

	// Missing url
	noURL := filepath.Join(dir, "nourl.json")
	_ = os.WriteFile(noURL, []byte(`{"password":"pw"}`), 0644)
	t.Setenv(ServiceFileEnv, noURL)
	if _, err := LoadService(); err == nil {
		t.Error("expected error for missing url")
	}
}

func TestServiceFilePathDefault(t *testing.T) {
	t.Setenv(ServiceFileEnv, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	got, err := ServiceFilePath()
	if err != nil {
		t.Fatalf("ServiceFilePath: %v", err)
	}
	want := filepath.Join(home, ".local", "state", "opencode", "service.json")
	if got != want {
		t.Errorf("ServiceFilePath = %q, want %q", got, want)
	}
}

func TestClientSendAuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"ses_x"}`))
	}))
	defer srv.Close()

	c := NewClientForService(testService(srv.URL), srv.Client())
	_, err := c.GetSession(context.Background(), "ses_x")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:test-password"))
	if gotAuth != want {
		t.Errorf("Authorization = %q, want %q", gotAuth, want)
	}
}

func TestGetSessionDecodeAndNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/session/ses_x" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       "ses_x",
			"location": map[string]any{"directory": "/gt/deacon"},
			"time":     map[string]any{"created": 1, "updated": 2},
		})
	}))
	defer srv.Close()

	c := NewClientForService(testService(srv.URL), srv.Client())
	sess, err := c.GetSession(context.Background(), "ses_x")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.ID != "ses_x" || sess.Location.Directory != "/gt/deacon" {
		t.Errorf("unexpected session: %+v", sess)
	}

	// 404 -> ErrNotFound
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"_tag":"SessionNotFoundError"}`))
	}))
	defer srv404.Close()
	c404 := NewClientForService(testService(srv404.URL), srv404.Client())
	_, err = c404.GetSession(context.Background(), "ses_gone")
	if err != ErrNotFound {
		t.Errorf("GetSession 404 = %v, want ErrNotFound", err)
	}
}

func TestDeleteSessionIdempotent(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/api/session/ses_gone":
			w.WriteHeader(http.StatusNotFound) // already gone
		case r.Method == http.MethodDelete && r.URL.Path == "/api/session/ses_live":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/session/ses_err":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()
	c := NewClientForService(testService(srv.URL), srv.Client())
	ctx := context.Background()

	if err := c.DeleteSession(ctx, "ses_gone"); err != nil {
		t.Errorf("DeleteSession 404 = %v, want nil (idempotent)", err)
	}
	if err := c.DeleteSession(ctx, "ses_live"); err != nil {
		t.Errorf("DeleteSession 200 = %v, want nil", err)
	}
	if err := c.DeleteSession(ctx, "ses_err"); err == nil {
		t.Error("DeleteSession 500 = nil, want error")
	}
	if len(methods) != 3 {
		t.Errorf("unexpected request log: %v", methods)
	}
}

func TestInterruptSession(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := NewClientForService(testService(srv.URL), srv.Client())
	if err := c.InterruptSession(context.Background(), "ses_x"); err != nil {
		t.Fatalf("InterruptSession: %v", err)
	}
	if gotPath != "/api/session/ses_x/interrupt" || gotQuery != "resume=false" {
		t.Errorf("interrupt request = %s?%s", gotPath, gotQuery)
	}
}

func TestValidSessionSegment(t *testing.T) {
	valid := []string{"/api/session/ses_abc123XYZ", "/api/session/ses_x/interrupt?resume=false"}
	for _, v := range valid {
		if !validSessionSegment(v) {
			t.Errorf("expected valid: %q", v)
		}
	}
	invalid := []string{
		"/api/session/../admin",
		"/api/session/ses_x?foo=bar baz",
		"/api/session/ses_\x00",
		"/api/session/sés",
	}
	for _, v := range invalid {
		if validSessionSegment(v) {
			t.Errorf("expected invalid: %q", v)
		}
	}
}

func TestClientRejectsUnsafeSessionID(t *testing.T) {
	c := NewClientForService(testService("http://127.0.0.1:1"), nil)
	err := c.DeleteSession(context.Background(), "../evil")
	if err == nil || !strings.Contains(err.Error(), "invalid path") {
		t.Errorf("DeleteSession with unsafe ID = %v, want invalid-path error", err)
	}
}
