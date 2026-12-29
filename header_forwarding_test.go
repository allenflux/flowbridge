package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseAnimeVideoRequestCapturesOnlyActualHeaders(t *testing.T) {
	for _, contentType := range []string{"application/json", "application/x-www-form-urlencoded"} {
		t.Run(contentType, func(t *testing.T) {
			body := `{"source_path":"https://input.example/source.jpg","apikey":"body-key","backend_headers":{"Authorization":["injected"],"X-Injected":["injected"]}}`
			if contentType != "application/json" {
				body = "source_path=https%3A%2F%2Finput.example%2Fsource.jpg&apikey=body-key&backend_headers=%7B%22X-Injected%22%3A%5B%22injected%22%5D%7D"
			}
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			request.Header.Set("Content-Type", contentType)
			request.Header.Set("Authorization", "Bearer actual-token")
			request.Header.Set("Apikey", "header-key")
			request.Header.Set("X-API-KEY", "alternate-key")
			request.Header.Set("X-SECRET-KEY", "preferred-secret")
			request.Header.Set("SECRETKEY", "legacy-secret")
			request.Header["X-Future-Auth"] = []string{"first", "second"}
			request.Header.Set("Connection", "X-Private-Hop")
			request.Header.Set("X-Private-Hop", "keep-me")
			before := request.Header.Clone()

			parsed, err := parseAnimeVideoRequest(request)
			if err != nil {
				t.Fatalf("parseAnimeVideoRequest: %v", err)
			}
			if parsed.APIKey != "body-key" {
				t.Errorf("APIKey = %q, want body-key", parsed.APIKey)
			}
			if !reflect.DeepEqual(parsed.BackendHeaders, before) {
				t.Fatalf("captured headers = %#v, want %#v", parsed.BackendHeaders, before)
			}
			if parsed.BackendHeaders.Get("X-Injected") != "" || parsed.BackendHeaders.Get("Authorization") != "Bearer actual-token" {
				t.Fatalf("body injected backend headers: %#v", parsed.BackendHeaders)
			}
			if !reflect.DeepEqual(request.Header, before) {
				t.Fatalf("parse modified incoming headers: %#v", request.Header)
			}
			request.Header["X-Future-Auth"][0] = "incoming-mutated"
			if got := parsed.BackendHeaders.Values("X-Future-Auth"); !reflect.DeepEqual(got, []string{"first", "second"}) {
				t.Fatalf("snapshot shares incoming header values: %#v", got)
			}
			parsed.BackendHeaders["X-Future-Auth"][1] = "snapshot-mutated"
			if request.Header["X-Future-Auth"][1] != "second" {
				t.Fatal("snapshot mutation changed incoming header values")
			}
		})
	}
}

func TestApplyBackendHeadersPreservesEveryHeader(t *testing.T) {
	headers := http.Header{
		"Authorization": {"Bearer token"},
		"Cookie":        {"session=one", "other=two"},
		"Connection":    {"X-Private-Hop, X-Second-Hop", "X-Third-Hop"},
		"Accept":        {""},
		"Apikey":        {"header-key", "another-key"},
		"X-Api-Key":     {"alternate-key"},
	}
	for _, name := range []string{
		"X-Private-Hop", "X-Second-Hop", "X-Third-Hop", "X-SECRET-KEY", "SECRETKEY",
		"Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"TE", "Trailer", "Transfer-Encoding", "Upgrade", "Host", "Content-Type", "Content-Length",
		"Content-Encoding", "Accept-Encoding", "User-Agent", "Content-MD5", "Content-Range", "Digest", "Expect",
		"Notify_URL", "Notify-URL",
	} {
		headers.Set(name, "value-"+name)
	}
	before := headers.Clone()
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	applyBackendHeaders(request, "body-key", headers)
	if !reflect.DeepEqual(request.Header, before) {
		t.Fatalf("outgoing headers = %#v, want %#v", request.Header, before)
	}
	request.Header["Cookie"][0] = "changed"
	if !reflect.DeepEqual(headers, before) {
		t.Fatal("outgoing request modified saved headers")
	}
}

func TestBackendClientForwardsHeadersAndEncodesStepBody(t *testing.T) {
	const source = "https://example.com/a.jpg?one=1&two=2"
	for _, contentType := range []string{"", "application/json; charset=utf-8", "multipart/form-data; boundary=original-boundary"} {
		t.Run(contentType, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.BackendBaseURL = "http://backend.example"
			backend := NewBackendClient(cfg)
			headers := http.Header{}
			if contentType != "" {
				headers.Set("Content-Type", contentType)
				headers.Set("Accept", "text/html")
				headers.Set("Apikey", "header-key")
				headers.Set("X-API-KEY", "alternate-key")
				headers.Set("User-Agent", "incoming-agent")
			}
			headers.Set("Accept-Encoding", "gzip, deflate, br, zstd")
			headers["X-Future-Auth"] = []string{"one", "two"}
			before := headers.Clone()
			compressed := encodeBackendTestBody(t, "gzip", []byte(`{"task_id":"backend-task","status":2}`))
			backend.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				for name, values := range before {
					if !reflect.DeepEqual(request.Header.Values(name), values) {
						t.Errorf("%s = %#v, want %#v", name, request.Header.Values(name), values)
					}
				}
				if contentType == "" && (request.Header.Get("Accept") != "application/json" || request.Header.Get("User-Agent") != "curl/8.7.1" ||
					request.Header.Get("Apikey") != "body-key" || request.Header.Get("X-API-KEY") != "body-key") {
					t.Errorf("missing backend defaults: %#v", request.Header)
				}
				if request.Method == http.MethodPost {
					var got string
					switch {
					case strings.HasPrefix(contentType, "application/json"):
						var body map[string]string
						if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						got = body["source_path"]
					default:
						got = request.PostFormValue("source_path")
					}
					if got != source {
						t.Errorf("backend POST source_path = %q, want %q", got, source)
					}
				} else if request.URL.Query().Get("task_id") != "backend-task" || request.URL.Query().Get("apikey") != "body-key" {
					t.Errorf("backend query = %s", request.URL.RawQuery)
				}
				response := testJSONResponse(request, http.StatusOK, string(compressed))
				response.Header.Set("Content-Encoding", "gzip")
				return response, nil
			})
			if _, resp, err := backend.PostForm(t.Context(), "/submit", map[string]string{"source_path": source}, " body-key ", headers); err != nil || backendTaskID(resp) != "backend-task" {
				t.Fatalf("backend submission = %#v, error = %v", resp, err)
			}
			if _, resp, err := backend.GetTask(t.Context(), "backend-task", " body-key ", headers); err != nil || backendStatus(resp) != StatusSuccess {
				t.Fatalf("backend query = %#v, error = %v", resp, err)
			}
			if !reflect.DeepEqual(headers, before) {
				t.Fatal("backend client modified saved headers")
			}
		})
	}
}

func TestBackendClientDoesNotForwardCredentialsAcrossOrigins(t *testing.T) {
	for _, redirect := range []struct {
		name, location string
		blocked        bool
	}{
		{name: "same origin", location: "/redirected"},
		{name: "different host", location: "http://another.example/redirected", blocked: true},
		{name: "different scheme", location: "https://backend.example/redirected", blocked: true},
		{name: "different port", location: "http://backend.example:81/redirected", blocked: true},
	} {
		t.Run(redirect.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.BackendBaseURL = "http://backend.example"
			backend := NewBackendClient(cfg)
			calls := 0
			backend.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					response := testJSONResponse(request, http.StatusTemporaryRedirect, `{}`)
					response.Header.Set("Location", redirect.location)
					return response, nil
				}
				if request.URL.Host != "backend.example" {
					t.Errorf("credentials reached another origin: %s", request.URL)
				}
				if request.Header.Get("X-Future-Auth") != "secret" {
					t.Errorf("same-origin redirect lost auth header: %#v", request.Header)
				}
				return testJSONResponse(request, http.StatusOK, `{"task_id":"backend-task","status":2}`), nil
			})
			_, _, err := backend.GetTask(context.Background(), "backend-task", "api-key", http.Header{"X-Future-Auth": {"secret"}})
			if redirect.blocked {
				if calls != 1 || err == nil {
					t.Fatalf("cross-origin redirect calls = %d, error = %v", calls, err)
				}
			} else if calls != 2 || err != nil {
				t.Fatalf("same-origin redirect calls = %d, error = %v", calls, err)
			}
		})
	}
}

func TestWorkerRetryAndSubmissionVisibilityRetainHeaders(t *testing.T) {
	_, store := newBatchTaskTestServer(t)
	cfg := defaultConfig()
	cfg.BackendBaseURL = "http://backend.example"
	cfg.MaxSubmitRetries = 1
	backend := NewBackendClient(cfg)
	req := AnimeVideoRequest{
		SourcePath: "https://input.example/source.jpg", SceneName: "goal_kick_portugal", TaskID: "retry-headers", APIKey: "api-key",
		BackendHeaders: http.Header{"X-Secret-Key": {"secret"}, "Authorization": {"Bearer token"}, "X-Future-Auth": {"one", "two"}},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	task, err := store.CreateAnimeVideoTask(context.Background(), req.TaskID, req, raw)
	if err != nil {
		t.Fatalf("CreateAnimeVideoTask: %v", err)
	}
	var methods []string
	backend.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		methods = append(methods, request.Method)
		for name, values := range req.BackendHeaders {
			if !reflect.DeepEqual(request.Header.Values(name), values) {
				t.Errorf("request %d lost %s: %#v", len(methods), name, request.Header.Values(name))
			}
		}
		if request.Header.Get("Apikey") != req.APIKey || request.Header.Get("X-API-KEY") != req.APIKey {
			t.Errorf("request %d lost API key aliases: %#v", len(methods), request.Header)
		}
		if request.Header.Get("X-Failed") != "" {
			t.Errorf("request %d inherited a failed response header", len(methods))
		}
		switch len(methods) {
		case 1:
			resp := testJSONResponse(request, http.StatusServiceUnavailable, `{"error":"unavailable"}`)
			resp.Header.Set("X-Failed", "ignore")
			return resp, nil
		case 2, 3:
			if request.URL.Query().Get("task_id") != "retry-headers_image" {
				t.Errorf("visibility query task_id = %q", request.URL.Query().Get("task_id"))
			}
			return testJSONResponse(request, http.StatusNotFound, `{"error":"not found"}`), nil
		default:
			resp := testJSONResponse(request, http.StatusOK, `{"task_id":"backend-task"}`)
			resp.Header.Set("X-Accepted", "retry")
			return resp, nil
		}
	})
	worker := NewWorker(store, backend, cfg)
	worker.submissionRecoveryWindow = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	response, result, err := worker.postBackendForm(ctx, task.ID, 1, "/submit", map[string]string{"task_id": "retry-headers_image"}, req.APIKey, req.BackendHeaders)
	if err != nil || backendTaskID(result) != "backend-task" {
		t.Fatalf("postBackendForm result = %#v, error = %v", result, err)
	}
	if response.headers.Get("X-Accepted") != "retry" || response.headers.Get("X-Failed") != "" {
		t.Fatalf("incorrect headers after retry: %v", response.headers)
	}
	if want := []string{http.MethodPost, http.MethodGet, http.MethodGet, http.MethodPost}; !reflect.DeepEqual(methods, want) {
		t.Fatalf("backend methods = %#v, want %#v", methods, want)
	}
}

func TestWorkerUsesPersistedHeadersForSubmissionsAndRecoveredPolling(t *testing.T) {
	for _, recovery := range []string{"fresh", "running-without-backend-id", "running-with-backend-id", "image-complete", "legacy-schema"} {
		t.Run(recovery, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.BackendBaseURL = "http://backend.example"
			cfg.DBPath = filepath.Join(t.TempDir(), "flowbridge.db")
			cfg.PollInterval = time.Millisecond
			cfg.TaskTimeout = 2 * time.Second
			cfg.HTTPTimeout = time.Second
			store, err := OpenStore(cfg.DBPath)
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			req := AnimeVideoRequest{
				SourcePath: "https://input.example/source.jpg", SceneName: "goal_kick_portugal",
				VideoSceneName: "disney_real_anime_greet", APIKey: "api-key", TaskID: "forwarded-headers",
				BackendHeaders: http.Header{"X-Secret-Key": {"secret"}, "Authorization": {"Bearer token"}, "X-Future-Auth": {"one", "two"}},
			}
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			task, err := store.CreateAnimeVideoTask(context.Background(), req.TaskID, req, raw)
			if err != nil {
				t.Fatalf("CreateAnimeVideoTask: %v", err)
			}
			accepted := http.Header{"X-Image-Accepted": {"one", "two"}}
			if recovery == "legacy-schema" {
				if _, err := store.db.Exec("ALTER TABLE workflow_steps DROP COLUMN response_headers"); err != nil {
					t.Fatalf("prepare old workflow schema: %v", err)
				}
			} else if recovery != "fresh" {
				if err := store.UpdateStepStart(context.Background(), task.ID, 1, json.RawMessage(`{}`)); err != nil {
					t.Fatalf("UpdateStepStart: %v", err)
				}
				if recovery == "running-with-backend-id" || recovery == "image-complete" {
					if err := store.UpdateStepAccepted(context.Background(), task.ID, 1, "image-task", json.RawMessage(`{"task_id":"image-task"}`), accepted); err != nil {
						t.Fatalf("UpdateStepAccepted: %v", err)
					}
				}
				if recovery == "image-complete" {
					backend := NewBackendClient(cfg)
					backend.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
						if request.Method != http.MethodGet || request.URL.Query().Get("task_id") != "image-task" {
							t.Errorf("unexpected request before restart: %s %s", request.Method, request.URL)
						}
						resp := testJSONResponse(request, http.StatusOK, `{"status":2,"out_data":["https://cdn.example/intermediate.jpg"]}`)
						resp.Header.Set("X-Image-Result", "done")
						return resp, nil
					})
					worker := NewWorker(store, backend, cfg)
					if _, _, err := worker.ensureAnimeImage(t.Context(), task, req, defaultBackendWorkflowSpec); err != nil {
						t.Fatalf("complete image before restart: %v", err)
					}
				}
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close original store: %v", err)
			}
			store, err = OpenStore(cfg.DBPath)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			backend := NewBackendClient(cfg)
			posts, polls := 0, 0
			backend.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				for name, values := range req.BackendHeaders {
					if !reflect.DeepEqual(request.Header.Values(name), values) {
						t.Errorf("%s %s lost %s: %#v", request.Method, request.URL, name, request.Header.Values(name))
					}
				}
				if request.Header.Get("Apikey") != req.APIKey || request.Header.Get("X-API-KEY") != req.APIKey {
					t.Errorf("missing API key on %s %s", request.Method, request.URL)
				}
				if request.URL.Path == backendUndressAnimeVideoPath || request.URL.Query().Get("task_id") == "video-task" {
					if got := request.Header.Values("X-Image-Accepted"); !reflect.DeepEqual(got, accepted.Values("X-Image-Accepted")) {
						t.Errorf("missing accepted headers on %s %s: %q", request.Method, request.URL, got)
					}
					if request.Header.Get("X-Image-Result") != "done" {
						t.Errorf("missing result headers on %s %s", request.Method, request.URL)
					}
				}
				if request.Method == http.MethodPost {
					posts++
					if request.URL.Path == backendUndressAnimeImagePath {
						resp := testJSONResponse(request, http.StatusOK, `{"task_id":"image-task"}`)
						resp.Header = accepted.Clone()
						return resp, nil
					}
					return testJSONResponse(request, http.StatusOK, `{"task_id":"video-task"}`), nil
				}
				polls++
				backendID := request.URL.Query().Get("task_id")
				if strings.HasSuffix(backendID, "_image") {
					resp := testJSONResponse(request, http.StatusOK, `{"task_id":"image-task","status":2}`)
					resp.Header = accepted.Clone()
					return resp, nil
				}
				if backendID == "image-task" {
					resp := testJSONResponse(request, http.StatusOK, `{"status":2,"out_data":["https://cdn.example/intermediate.jpg"]}`)
					resp.Header.Set("X-Image-Result", "done")
					return resp, nil
				}
				return testJSONResponse(request, http.StatusOK, `{"status":2,"out_data":["https://cdn.example/final.mp4"]}`), nil
			})
			worker := NewWorker(store, backend, cfg)
			if err := worker.runTask(context.Background(), task.ID); err != nil {
				t.Fatalf("runTask: %v", err)
			}
			wantPosts, wantPolls := 2, 2
			if recovery != "fresh" && recovery != "legacy-schema" {
				wantPosts = 1
			}
			if recovery == "running-without-backend-id" {
				wantPolls = 3
			}
			if recovery == "image-complete" {
				wantPolls = 1
			}
			if posts != wantPosts || polls != wantPolls {
				t.Fatalf("POSTs = %d, polls = %d; want %d, %d", posts, polls, wantPosts, wantPolls)
			}
		})
	}
}

func TestWorkerDeadlineFinalCheckRetainsHeaders(t *testing.T) {
	cfg := defaultConfig()
	cfg.BackendBaseURL = "http://backend.example"
	cfg.HTTPTimeout = time.Second
	cfg.PollInterval = time.Second
	backend := NewBackendClient(cfg)
	requests := 0
	backend.client.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.Header.Get("X-Secret-Key") != "secret" || request.Header.Get("X-Future-Auth") != "future" {
			t.Errorf("deadline check lost credentials: %#v", request.Header)
		}
		if request.Context().Err() != nil {
			t.Errorf("backend request used expired context: %v", request.Context().Err())
		}
		if requests == 1 {
			return testJSONResponse(request, http.StatusOK, `{"task_id":"backend-task","status":1}`), nil
		}
		response := testJSONResponse(request, http.StatusOK, `{"task_id":"backend-task","status":2}`)
		response.Header.Set("X-Deadline-Result", "final")
		return response, nil
	})
	worker := NewWorker(nil, backend, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	response, _, err := worker.waitBackendTask(ctx, 0, 1, "backend-task", "api-key", http.Header{"X-Secret-Key": {"secret"}, "X-Future-Auth": {"future"}})
	if err != nil || requests != 2 {
		t.Fatalf("waitBackendTask final check error = %v, requests = %d", err, requests)
	}
	if response.headers.Get("X-Deadline-Result") != "final" {
		t.Error("missing response header from final check")
	}
}

func TestPublicTaskResponsesDoNotExposeStoredAuthenticationHeaders(t *testing.T) {
	server, store := newBatchTaskTestServer(t)
	create := httptest.NewRequest(http.MethodPost, "/api/public/generate/undress/anime/video", strings.NewReader(`{"source_path":"https://input.example/source.jpg","scene_name":"goal_kick_portugal","task_id":"private-headers"}`))
	create.Header.Set("Content-Type", "application/json")
	create.Header.Set("Apikey", "private-api-key")
	create.Header.Set("X-Secret-Key", "private-secret")
	create.Header.Set("Authorization", "Bearer private-token")
	create.Header.Set("Cookie", "session=private-cookie")
	created := httptest.NewRecorder()
	server.ServeHTTP(created, create)
	if created.Code != http.StatusOK {
		t.Fatalf("create status = %d: %s", created.Code, created.Body.String())
	}
	detail, err := store.GetTaskDetail(context.Background(), "private-headers")
	if err != nil {
		t.Fatalf("GetTaskDetail: %v", err)
	}
	var stored AnimeVideoRequest
	if err := json.Unmarshal(detail.RequestPayload, &stored); err != nil || stored.BackendHeaders.Get("X-Secret-Key") != "private-secret" {
		t.Fatalf("headers were not persisted: %s, error = %v", detail.RequestPayload, err)
	}
	responses := []string{created.Body.String()}
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/public/task?task_id=private-headers", nil),
		httptest.NewRequest(http.MethodPost, publicTaskDetailsPath, strings.NewReader(`["private-headers"]`)),
	} {
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("query status = %d: %s", response.Code, response.Body.String())
		}
		responses = append(responses, response.Body.String())
	}
	for _, response := range responses {
		for _, secret := range []string{"backend_headers", "private-api-key", "private-secret", "private-token", "private-cookie"} {
			if strings.Contains(response, secret) {
				t.Errorf("public response leaked %q: %s", secret, response)
			}
		}
	}
	admin := httptest.NewRecorder()
	server.ServeHTTP(admin, httptest.NewRequest(http.MethodGet, "/admin/workflows/private-headers", nil))
	if admin.Code != http.StatusOK {
		t.Fatalf("admin status = %d: %s", admin.Code, admin.Body.String())
	}
	for _, secret := range []string{"private-api-key", "private-secret", "private-token", "private-cookie"} {
		if strings.Contains(admin.Body.String(), secret) {
			t.Errorf("admin response leaked %q", secret)
		}
	}
	after, err := store.GetTaskDetail(context.Background(), "private-headers")
	if err != nil {
		t.Fatalf("reload task after admin render: %v", err)
	}
	if !reflect.DeepEqual(after.RequestPayload, detail.RequestPayload) {
		t.Fatalf("admin redaction modified stored credentials: %s", after.RequestPayload)
	}
}
