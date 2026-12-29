package main

import (
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkflowForwardsOriginalAndSuccessfulImageHeadersOverHTTP(t *testing.T) {
	const source = "https://input.example/photo.jpg"
	const image = "https://cdn.example/image.jpg"
	original := http.Header{
		"Content-Type":    {"application/x-www-form-urlencoded"},
		"User-Agent":      {"private-agent/1.0"},
		"Accept":          {"application/vnd.private-client+json"},
		"Accept-Encoding": {"gzip, deflate, br, zstd"},
		"Connection":      {"X-Route"},
		"X-Route":         {"private-route"},
		"Notify-Url":      {"https://private-hook.example/notify"},
		"Apikey":          {"private-key"},
		"X-Api-Key":       {"private-alternate"},
		"X-Multi":         {"private-first", "private-second"},
	}
	videoHeaders := http.Header{
		"X-Accepted": {"private-accepted-a", "private-accepted-b"},
		"X-Result":   {"private-result-a", "private-result-b"},
		"X-Revision": {"private-final"},
	}
	steps := []struct {
		path, sourcePath, pollID string
		responseHeaders          http.Header
		body                     string
	}{
		{path: backendUndressAnimeImagePath, sourcePath: source, body: `{"task_id":"image"}`,
			responseHeaders: http.Header{
				"X-Accepted": videoHeaders.Values("X-Accepted"),
				"X-Revision": {"private-initial"},
				"X-Multi":    {"private-submit-conflict"},
			}},
		{pollID: "image", body: `{"task_id":"image","status":1}`,
			responseHeaders: http.Header{"X-Running": {"private-in-progress"}}},
		{pollID: "image", body: `{"task_id":"image","status":2,"out_data":["` + image + `"]}`,
			responseHeaders: http.Header{
				"X-Result":   videoHeaders.Values("X-Result"),
				"X-Revision": {"private-final"},
				"X-Multi":    {"private-result-conflict"},
			}},
		{path: backendUndressAnimeVideoPath, sourcePath: image, body: `{"task_id":"video"}`},
		{pollID: "video", body: `{"task_id":"video","status":2,"out_data":["https://cdn.example/movie.mp4"]}`},
	}
	var calls atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if n > len(steps) {
			t.Errorf("unexpected call %d", n)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Proto != "HTTP/1.1" {
			t.Errorf("call %d negotiated %s with connection-specific headers", n, r.Proto)
		}
		step := steps[n-1]
		if step.pollID != "" {
			if r.Method != http.MethodGet || r.URL.Path != "/api/public/task" || r.URL.Query().Get("task_id") != step.pollID {
				t.Errorf("call %d = %s %s, want poll for %s", n, r.Method, r.URL, step.pollID)
			}
		} else if r.Method != http.MethodPost || r.URL.Path != step.path || r.PostFormValue("source_path") != step.sourcePath {
			t.Errorf("call %d = %s %s, form %v, want POST %s with source %q", n, r.Method, r.URL.Path, r.PostForm, step.path, step.sourcePath)
		}
		checkHeaders := func(want http.Header) {
			for name, values := range want {
				if got := r.Header.Values(name); !slices.Equal(got, values) {
					t.Errorf("call %d %s = %q, want %q", n, name, got, values)
				}
			}
		}
		checkHeaders(original)
		if step.path == backendUndressAnimeVideoPath || step.pollID == "video" {
			checkHeaders(videoHeaders)
		}
		if r.Header.Values("X-Running") != nil {
			t.Errorf("call %d carried a pending response header", n)
		}
		if encoding := r.Header.Get("Content-Encoding"); encoding != "" {
			t.Errorf("call %d inherited response compression %q", n, encoding)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		for name, values := range step.responseHeaders {
			w.Header()[name] = values
		}
		compressed := gzip.NewWriter(w)
		if _, err := compressed.Write([]byte(step.body)); err != nil {
			t.Error(err)
		}
		if err := compressed.Close(); err != nil {
			t.Error(err)
		}
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()

	cfg := defaultConfig()
	cfg.BackendBaseURL = upstream.URL
	cfg.PollInterval = time.Millisecond
	cfg.TaskTimeout = 5 * time.Second
	cfg.DBPath = filepath.Join(t.TempDir(), "workflow.db")
	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	backend := NewBackendClient(cfg)
	backend.client.Transport = newBackendTransport(upstream.Client().Transport.(*http.Transport).Clone())
	defer backend.CloseIdleConnections()
	worker := NewWorker(store, backend, cfg)
	server := NewServer(cfg, store, worker)
	checkResponse := func(r *http.Request) {
		t.Helper()
		response := httptest.NewRecorder()
		server.ServeHTTP(response, r)
		if response.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", r.URL, response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "private-") {
			t.Errorf("%s exposed header values", r.URL)
		}
		for name, values := range response.Header() {
			if strings.Contains(strings.Join(values, ","), "private-") {
				t.Errorf("%s exposed %s in response headers", r.URL, name)
			}
		}
	}
	form := url.Values{"source_path": {source}, "scene_name": {"goal_kick_portugal"}, "task_id": {"header-workflow"}}
	create := httptest.NewRequest(http.MethodPost, "/api/public/generate/undress/anime/video", strings.NewReader(form.Encode()))
	create.Header = original.Clone()
	checkResponse(create)
	task, err := store.GetPublicTask(t.Context(), "header-workflow")
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.runTask(t.Context(), task.ID); err != nil {
		t.Fatal(err)
	}
	if n := int(calls.Load()); n != len(steps) {
		t.Fatalf("got %d backend calls, want %d", n, len(steps))
	}
	checkResponse(httptest.NewRequest(http.MethodGet, "/api/public/task?task_id=header-workflow", nil))
	checkResponse(httptest.NewRequest(http.MethodPost, publicTaskDetailsPath, strings.NewReader(`["header-workflow"]`)))
	checkResponse(httptest.NewRequest(http.MethodGet, "/admin/workflows/header-workflow", nil))
}
