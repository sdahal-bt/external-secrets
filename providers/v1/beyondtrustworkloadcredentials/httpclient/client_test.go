/*
Copyright © The ESO Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	btwcutil "github.com/external-secrets/external-secrets/providers/v1/beyondtrustworkloadcredentials/util"
)

// listResponse is one scripted reply of the fake list endpoint.
type listResponse struct {
	status int
	body   string
}

func page(paths []string, next string) listResponse {
	items := make([]btwcutil.KVListItem, 0, len(paths))
	for _, p := range paths {
		items = append(items, btwcutil.KVListItem{Path: p, Type: "static"})
	}
	resp := map[string]any{"data": items}
	if next != "" {
		resp["nextCursor"] = next
	} else {
		resp["nextCursor"] = nil
	}
	b, _ := json.Marshal(resp)
	return listResponse{status: http.StatusOK, body: string(b)}
}

func apiError(status int, code string) listResponse {
	return listResponse{status: status, body: fmt.Sprintf(`{"code":%q,"message":"test error"}`, code)}
}

// fakeListServer replies to GET /static with the scripted responses in order and records
// the query of every request it receives.
type fakeListServer struct {
	mu        sync.Mutex
	responses []listResponse
	queries   []url.Values
}

func (f *fakeListServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != "/static" {
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusTeapot)
		return
	}
	f.queries = append(f.queries, r.URL.Query())
	if len(f.responses) == 0 {
		http.Error(w, "no more scripted responses", http.StatusTeapot)
		return
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.status)
	_, _ = w.Write([]byte(resp.body))
}

func newTestClient(t *testing.T, responses ...listResponse) (*Client, *fakeListServer) {
	t.Helper()
	fake := &fakeListServer{responses: responses}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, "test-token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c, fake
}

func paths(items []btwcutil.KVListItem) []string {
	out := make([]string, 0, len(items))
	for _, i := range items {
		out = append(out, i.Path)
	}
	return out
}

func cursors(queries []url.Values) []string {
	out := make([]string, 0, len(queries))
	for _, q := range queries {
		out = append(out, q.Get("cursor"))
	}
	return out
}

func TestGetSecretsPagination(t *testing.T) {
	folder := "payments"

	tests := []struct {
		name        string
		responses   []listResponse
		wantPaths   []string
		wantCursors []string
		wantErr     string
		wantAPI404  bool
	}{
		{
			name:        "server without pagination returns a single page",
			responses:   []listResponse{{status: http.StatusOK, body: `{"data":[{"path":"payments/a","type":"static"}]}`}},
			wantPaths:   []string{"payments/a"},
			wantCursors: []string{""},
		},
		{
			name:        "empty folder",
			responses:   []listResponse{page(nil, "")},
			wantPaths:   []string{},
			wantCursors: []string{""},
		},
		{
			name: "multiple pages are joined in order",
			responses: []listResponse{
				page([]string{"payments/a", "payments/b"}, "c1"),
				page([]string{"payments/c"}, "c2"),
				page([]string{"payments/d"}, ""),
			},
			wantPaths:   []string{"payments/a", "payments/b", "payments/c", "payments/d"},
			wantCursors: []string{"", "c1", "c2"},
		},
		{
			name: "empty page in the middle is not the end",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				page(nil, "c2"),
				page([]string{"payments/b"}, ""),
			},
			wantPaths:   []string{"payments/a", "payments/b"},
			wantCursors: []string{"", "c1", "c2"},
		},
		{
			name: "cursor_invalid restarts from the first page once",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				apiError(http.StatusBadRequest, errCodeCursorInvalid),
				page([]string{"payments/a"}, "c1b"),
				page([]string{"payments/b"}, ""),
			},
			wantPaths:   []string{"payments/a", "payments/b"},
			wantCursors: []string{"", "c1", "", "c1b"},
		},
		{
			name: "second cursor_invalid fails",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				apiError(http.StatusBadRequest, errCodeCursorInvalid),
				page([]string{"payments/a"}, "c1b"),
				apiError(http.StatusBadRequest, errCodeCursorInvalid),
			},
			wantErr:     errCodeCursorInvalid,
			wantCursors: []string{"", "c1", "", "c1b"},
		},
		{
			name: "other 400 does not restart",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				apiError(http.StatusBadRequest, "request_invalid"),
			},
			wantErr:     "request_invalid",
			wantCursors: []string{"", "c1"},
		},
		{
			name: "failing page returns an error and no data",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				apiError(http.StatusInternalServerError, "internal_error"),
			},
			wantErr:     "internal_error",
			wantCursors: []string{"", "c1"},
		},
		{
			name:        "404 on the first page is reported as an API 404",
			responses:   []listResponse{apiError(http.StatusNotFound, "folder_not_found")},
			wantErr:     "folder_not_found",
			wantAPI404:  true,
			wantCursors: []string{""},
		},
		{
			name: "404 on a later page is not reported as an API 404",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				apiError(http.StatusNotFound, "folder_not_found"),
			},
			wantErr:     "list is incomplete",
			wantCursors: []string{"", "c1"},
		},
		{
			name: "repeated cursor fails",
			responses: []listResponse{
				page([]string{"payments/a"}, "c1"),
				page([]string{"payments/b"}, "c1"),
			},
			wantErr:     "repeated cursor",
			wantCursors: []string{"", "c1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newTestClient(t, tc.responses...)

			got, err := c.GetSecrets(context.Background(), &folder, true)

			if diff := cmp.Diff(tc.wantCursors, cursors(fake.queries)); diff != "" {
				t.Errorf("cursors sent (-want +got):\n%s", diff)
			}
			for i, q := range fake.queries {
				if q.Get("pageSize") != strconv.Itoa(listPageSize) {
					t.Errorf("request %d: pageSize = %q, want %d", i, q.Get("pageSize"), listPageSize)
				}
				if q.Get("path") != folder || q.Get("recursive") != "true" {
					t.Errorf("request %d: query = %v, want path=%s and recursive=true", i, q, folder)
				}
			}

			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got items %v", tc.wantErr, paths(got))
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %q, want it to contain %q", err, tc.wantErr)
				}
				if got != nil {
					t.Errorf("expected no items on error, got %v", paths(got))
				}
				var apiErr *APIError
				is404 := errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
				if is404 != tc.wantAPI404 {
					t.Errorf("error is API 404 = %v, want %v", is404, tc.wantAPI404)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantPaths, paths(got)); diff != "" {
				t.Errorf("items (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetSecretsSendsCursorUnchanged(t *testing.T) {
	// Cursors are opaque and URL-safe base64; make sure they round-trip exactly.
	cursor := "eyJ2IjoxLCJsYXN0IjoiNmYxYzJhOWUifQ=="
	c, fake := newTestClient(t,
		page([]string{"a"}, cursor),
		page([]string{"b"}, ""),
	)

	if _, err := c.GetSecrets(context.Background(), nil, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if diff := cmp.Diff([]string{"", cursor}, cursors(fake.queries)); diff != "" {
		t.Errorf("cursors sent (-want +got):\n%s", diff)
	}
	if fake.queries[0].Has("path") || fake.queries[0].Has("recursive") {
		t.Errorf("unexpected path/recursive params: %v", fake.queries[0])
	}
}

func TestGetSecretsStopsOnCanceledContext(t *testing.T) {
	c, _ := newTestClient(t, page([]string{"a"}, "c1"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := c.GetSecrets(ctx, nil, true); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestParseErrorCode(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantCode string
		wantMsg  string
	}{
		{
			name:     "code and message",
			body:     `{"code":"cursor_invalid","message":"cursor expired"}`,
			wantCode: "cursor_invalid",
			wantMsg:  "cursor_invalid: cursor expired",
		},
		{
			name:    "legacy error field",
			body:    `{"error":"bad_request","message":"nope"}`,
			wantMsg: "bad_request: nope",
		},
		{
			name:    "unstructured body",
			body:    `oops`,
			wantMsg: "unexpected response",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := parseError([]byte(tc.body), http.StatusBadRequest, "/static")
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %T", err)
			}
			if apiErr.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", apiErr.Code, tc.wantCode)
			}
			if !strings.Contains(apiErr.Message, tc.wantMsg) {
				t.Errorf("Message = %q, want it to contain %q", apiErr.Message, tc.wantMsg)
			}
		})
	}
}
