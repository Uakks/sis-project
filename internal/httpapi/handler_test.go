package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Uakks/sis-project/internal/analyzer"
	"github.com/Uakks/sis-project/internal/service"
	"github.com/Uakks/sis-project/internal/task"
)

const sampleRequest = `{"password":"Fiction123!"}`

type gatedAnalyzer struct {
	entered chan struct{}
	release chan struct{}
}

func (a gatedAnalyzer) Analyze(password string) (task.Result, error) {
	return a.AnalyzeContext(context.Background(), password)
}

func (a gatedAnalyzer) AnalyzeContext(ctx context.Context, password string) (task.Result, error) {
	a.entered <- struct{}{}
	select {
	case <-a.release:
		return (analyzer.PasswordAnalyzer{}).Analyze(password)
	case <-ctx.Done():
		return task.Result{}, ctx.Err()
	}
}

func startAPI(t *testing.T, a analyzer.Analyzer, capacity int) (*service.Service, http.Handler) {
	t.Helper()
	tasks := service.NewService(a)
	if err := tasks.Start(2, capacity); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tasks.Stop)
	return tasks, New(tasks)
}

func waitForAnalysis(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start analysis")
	}
}

func request(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
	return response
}

func requireJSON(t *testing.T, response *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if response.Code != status || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("response = %d, type %q, body %s; want status %d and JSON",
			response.Code, response.Header().Get("Content-Type"), response.Body, status)
	}
	var got, want any
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatalf("decode expected body: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("body = %s; want %s", response.Body, body)
	}
}

func TestHTTPTaskLifecycle(t *testing.T) {
	a := gatedAnalyzer{entered: make(chan struct{}, 1), release: make(chan struct{})}
	tasks, handler := startAPI(t, a, 1)
	release := sync.OnceFunc(func() { close(a.release) })
	t.Cleanup(release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	response := httptest.NewRecorder()
	post := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks", strings.NewReader(sampleRequest))
	returned := make(chan struct{})
	go func() {
		handler.ServeHTTP(response, post)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("POST blocked while analysis was held by the test")
	}

	requireJSON(t, response, http.StatusAccepted, `{"id":1,"status":"queued"}`)
	location := response.Header().Get("Location")
	if location != "/tasks/1" {
		t.Fatalf("Location = %q; want /tasks/1", location)
	}
	waitForAnalysis(t, a.entered)
	requireJSON(t, request(handler, http.MethodGet, location, ""), http.StatusOK, `{"id":1,"status":"processing"}`)

	// The submitting client can leave while the accepted analysis is running.
	cancel()
	release()
	tasks.Stop()
	requireJSON(t, request(handler, http.MethodGet, location, ""), http.StatusOK,
		`{"id":1,"status":"completed","result":{"score":5,"strength":"Strong","length":11,
		"has_upper":true,"has_lower":true,"has_digit":true,"has_special":true}}`)
}

func TestHTTPValidation(t *testing.T) {
	_, handler := startAPI(t, analyzer.PasswordAnalyzer{}, 1)
	const invalidBody = `{"error":"request body must contain a single JSON object with a password field"}`
	const invalidPassword = `{"error":"password cannot be empty or whitespace-only"}`
	const oversized = `{"error":"request body exceeds 64 KiB"}`
	for _, tc := range []struct {
		name   string
		input  string
		status int
		body   string
	}{
		{"empty body", "", http.StatusBadRequest, invalidBody},
		{"malformed JSON", `{"password":`, http.StatusBadRequest, invalidBody},
		{"wrong JSON type", `{"password":123}`, http.StatusBadRequest, invalidBody},
		{"null body", `null`, http.StatusBadRequest, invalidBody},
		{"unknown field", `{"password":"Fiction123!","extra":true}`, http.StatusBadRequest, invalidBody},
		{"trailing JSON value", sampleRequest + `{}`, http.StatusBadRequest, invalidBody},
		{"missing password", `{}`, http.StatusBadRequest, invalidPassword},
		{"whitespace password", `{"password":" \t"}`, http.StatusBadRequest, invalidPassword},
		{"oversized password", `{"password":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge, oversized},
		{"oversized trailing whitespace", sampleRequest + strings.Repeat(" ", maxBodyBytes), http.StatusRequestEntityTooLarge, oversized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireJSON(t, request(handler, http.MethodPost, "/tasks", tc.input), tc.status, tc.body)
		})
	}

	requireJSON(t, request(handler, http.MethodGet, "/tasks/1", ""), http.StatusNotFound, `{"error":"task not found"}`)
	requireJSON(t, request(handler, http.MethodGet, "/tasks/zero", ""), http.StatusBadRequest, `{"error":"task ID must be a positive integer"}`)
	response := request(handler, http.MethodPut, "/tasks", sampleRequest)
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != http.MethodPost {
		t.Errorf("PUT /tasks = %d, Allow %q; want 405 and Allow: POST", response.Code, response.Header().Get("Allow"))
	}
}

func TestHTTPCanceledSubmission(t *testing.T) {
	_, handler := startAPI(t, analyzer.PasswordAnalyzer{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	post := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks", strings.NewReader(sampleRequest))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, post)
	requireJSON(t, response, http.StatusRequestTimeout, `{"error":"context canceled"}`)
	requireJSON(t, request(handler, http.MethodGet, "/tasks/1", ""), http.StatusNotFound, `{"error":"task not found"}`)
}

func TestHTTPFullQueueAndShutdown(t *testing.T) {
	a := gatedAnalyzer{entered: make(chan struct{}, 3), release: make(chan struct{})}
	tasks, handler := startAPI(t, a, 1)
	release := sync.OnceFunc(func() { close(a.release) })
	t.Cleanup(release)

	for id := 1; id <= 2; id++ {
		requireJSON(t, request(handler, http.MethodPost, "/tasks", sampleRequest), http.StatusAccepted,
			fmt.Sprintf(`{"id":%d,"status":"queued"}`, id))
		waitForAnalysis(t, a.entered)
	}
	requireJSON(t, request(handler, http.MethodPost, "/tasks", sampleRequest), http.StatusAccepted, `{"id":3,"status":"queued"}`)
	requireJSON(t, request(handler, http.MethodPost, "/tasks", sampleRequest), http.StatusServiceUnavailable, `{"error":"task queue is full"}`)
	requireJSON(t, request(handler, http.MethodGet, "/tasks/4", ""), http.StatusNotFound, `{"error":"task not found"}`)

	tasks.BeginShutdown()
	requireJSON(t, request(handler, http.MethodPost, "/tasks", sampleRequest), http.StatusServiceUnavailable, `{"error":"worker pool is unavailable"}`)
	requireJSON(t, request(handler, http.MethodGet, "/tasks/3", ""), http.StatusOK, `{"id":3,"status":"queued"}`)
	release()
	tasks.Stop()
	requireJSON(t, request(handler, http.MethodGet, "/tasks/3", ""), http.StatusOK,
		`{"id":3,"status":"completed","result":{"score":5,"strength":"Strong","length":11,
		"has_upper":true,"has_lower":true,"has_digit":true,"has_special":true}}`)
}

func TestHTTPConcurrentRequests(t *testing.T) {
	const count = 32
	_, handler := startAPI(t, analyzer.PasswordAnalyzer{}, count)
	ids := make(chan int, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			post := request(handler, http.MethodPost, "/tasks", sampleRequest)
			var created taskResponse
			if err := json.Unmarshal(post.Body.Bytes(), &created); err != nil ||
				post.Code != http.StatusAccepted || created.ID <= 0 || created.Status != task.Queued {
				t.Errorf("POST response = %d %s, decode error = %v", post.Code, post.Body, err)
				return
			}
			ids <- created.ID

			get := request(handler, http.MethodGet, post.Header().Get("Location"), "")
			var got taskResponse
			if err := json.Unmarshal(get.Body.Bytes(), &got); err != nil || get.Code != http.StatusOK || got.ID != created.ID {
				t.Errorf("GET response for task %d = %d %s, decode error = %v", created.ID, get.Code, get.Body, err)
			}
		}()
	}
	wg.Wait()
	close(ids)
	seen := make(map[int]bool)
	for id := range ids {
		if seen[id] {
			t.Errorf("duplicate task ID %d", id)
		}
		seen[id] = true
	}
	if len(seen) != count {
		t.Errorf("got %d distinct task IDs; want %d", len(seen), count)
	}
}
