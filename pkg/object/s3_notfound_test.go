//go:build !nos3
// +build !nos3

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package object

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/sirupsen/logrus"
)

// mutate_test_job_number: 7
func s3NotFoundTestServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct := "application/xml"
		if strings.HasPrefix(body, "<html") {
			ct = "text/html"
		} else if body == "" {
			ct = "text/plain"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newS3NotFoundTestClient(t *testing.T, endpoint string) *s3client {
	t.Helper()
	t.Setenv("AWS_REGION", "eu-frankfurt-1")
	t.Setenv("AWS_DEFAULT_REGION", "eu-frankfurt-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "sk")
	stor, err := newS3(endpoint, "ak", "sk", "")
	if err != nil {
		t.Fatalf("newS3() error = %v", err)
	}
	return stor.(*s3client)
}

func TestS3GetMissingObjectIsTypedNotFound(t *testing.T) {
	body := `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message><Key>chunks/0/0/1_0_4096</Key></Error>`
	srv := s3NotFoundTestServer(t, http.StatusNotFound, body)
	client := newS3NotFoundTestClient(t, srv.URL+"/bucket")

	_, err := client.Get(t.Context(), "chunks/0/0/1_0_4096", 0, -1)
	if err == nil {
		t.Fatalf("Get() of missing key = nil error, want error")
	}
	if !errors.Is(err, utils.ErrObjectNotFound) {
		t.Fatalf("Get() error does not satisfy utils.ErrObjectNotFound: %v", err)
	}
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("Get() error is not *NotFoundError: %T", err)
	}
	if nf.Key != "chunks/0/0/1_0_4096" {
		t.Fatalf("Key = %q, want %q", nf.Key, "chunks/0/0/1_0_4096")
	}
	if nf.Status != http.StatusNotFound {
		t.Fatalf("Status = %d, want %d", nf.Status, http.StatusNotFound)
	}
	if nf.Code != "NoSuchKey" {
		t.Fatalf("Code = %q, want %q", nf.Code, "NoSuchKey")
	}
	if nf.Err == nil {
		t.Fatalf("Err (wrapped SDK error) is nil")
	}
	if nf.Unwrap() == nil {
		t.Fatalf("Unwrap() must expose the original SDK error")
	}
}

func TestS3GetOtherErrorsAreNotTypedNotFound(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "NoSuchBucket",
			status: http.StatusNotFound,
			body:   `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`,
		},
		{
			name:   "AccessDenied",
			status: http.StatusForbidden,
			body:   `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`,
		},
		{
			name:   "InternalError",
			status: http.StatusInternalServerError,
			body:   `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>We encountered an internal error.</Message></Error>`,
		},
		{
			name:   "NoXMLBody",
			status: http.StatusNotFound,
			body:   `<html><body>proxy says no</body></html>`,
		},
		{
			name:   "EmptyBody",
			status: http.StatusNotFound,
			body:   ``,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := s3NotFoundTestServer(t, c.status, c.body)
			client := newS3NotFoundTestClient(t, srv.URL+"/bucket")

			_, err := client.Get(t.Context(), "chunks/0/0/1_0_4096", 0, -1)
			if err == nil {
				t.Fatalf("Get() = nil error, want error for %s", c.name)
			}
			if errors.Is(err, utils.ErrObjectNotFound) {
				t.Fatalf("%s must not satisfy utils.ErrObjectNotFound, got %v", c.name, err)
			}
			var nf *NotFoundError
			if errors.As(err, &nf) {
				t.Fatalf("%s must not be *NotFoundError, got %v", c.name, err)
			}
		})
	}
}

type s3LogCapture struct {
	mu       sync.Mutex
	messages []string
}

func (h *s3LogCapture) Fire(e *logrus.Entry) error {
	h.mu.Lock()
	h.messages = append(h.messages, e.Message)
	h.mu.Unlock()
	return nil
}

func (h *s3LogCapture) Levels() []logrus.Level { return logrus.AllLevels }

func (h *s3LogCapture) count(substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.messages {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

func clearS3NotFoundLogged() {
	s3NotFoundLogged.Range(func(key, _ any) bool {
		s3NotFoundLogged.Delete(key)
		return true
	})
}

func TestS3GetNotFoundAnswerLoggedOnce(t *testing.T) {
	clearS3NotFoundLogged()
	responses := []struct {
		status int
		body   string
	}{
		{http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`},
		{http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotFound</Code><Message>The resource you requested does not exist</Message></Error>`},
		{http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`},
	}
	var idx int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := idx
		if i < len(responses)-1 {
			idx++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(responses[i].status)
		_, _ = w.Write([]byte(responses[i].body))
	}))
	defer srv.Close()
	client := newS3NotFoundTestClient(t, srv.URL+"/bucket")

	hook := &s3LogCapture{}
	logger.AddHook(hook)

	for range responses {
		if _, err := client.Get(t.Context(), "chunks/0/0/1_0_4096", 0, -1); err == nil {
			t.Fatalf("Get() = nil error, want error")
		}
	}

	if got := hook.count("S3_GET_NOT_FOUND"); got != 2 {
		t.Fatalf("S3_GET_NOT_FOUND lines = %d, want 2", got)
	}
	if got := hook.count(`code="NoSuchKey" xml=true proven=true`); got != 1 {
		t.Fatalf("proven=true lines = %d, want 1", got)
	}
	if got := hook.count(`code="NotFound" xml=true proven=false`); got != 1 {
		t.Fatalf("proven=false lines = %d, want 1", got)
	}
}

// TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped — the NotFound code (derived
// by the SDK from the HTTP status) does not prove a missing object even with
// an extended list, unless the error body is S3-XML: an HTML answer from a
// proxy or a wrong endpoint with the same 404 is not typed.
func TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped(t *testing.T) {
	clearS3NotFoundLogged()
	orig := s3MissingCodes
	s3MissingCodes = []string{"NoSuchKey", "NotFound"}
	t.Cleanup(func() { s3MissingCodes = orig })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<html><body>proxy says no</body></html>`))
	}))
	t.Cleanup(srv.Close)
	client := newS3NotFoundTestClient(t, srv.URL+"/bucket")
	hook := &s3LogCapture{}
	logger.AddHook(hook)
	_, err := client.Get(t.Context(), "chunks/0/0/1_0_4096", 0, -1)
	if err == nil {
		t.Fatalf("Get() = nil error, want error")
	}
	if errors.Is(err, utils.ErrObjectNotFound) {
		t.Fatalf("HTML 404 body with NotFound in the list must not be typed, got %v", err)
	}
	var nf *NotFoundError
	if errors.As(err, &nf) {
		t.Fatalf("HTML 404 body must not produce *NotFoundError, got %v", err)
	}
	if got := hook.count(`code="NotFound" xml=false proven=false`); got != 1 {
		t.Fatalf("marker lines xml=false proven=false = %d, want 1", got)
	}

	// empty body (the same SDK NotFound code derived from the HTTP status) is
	// not a proof either; the marker for this case is covered by the
	// (code, body format) dedup test below.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(empty.Close)
	client2 := newS3NotFoundTestClient(t, empty.URL+"/bucket")
	_, err = client2.Get(t.Context(), "chunks/0/0/1_0_4096", 0, -1)
	if err == nil {
		t.Fatalf("Get() = nil error, want error (empty body)")
	}
	if errors.Is(err, utils.ErrObjectNotFound) {
		t.Fatalf("empty 404 body must not be typed, got %v", err)
	}
}

// TestS3GetNotFoundMarkerDeduplicatedByCodeAndBodyFormat — the S3_GET_NOT_FOUND
// marker is deduplicated by the (code, body format) pair: the same NotFound
// code answered first with a proxy HTML body and later with an S3-XML body is
// logged twice — fails if the dedup key is the code alone.
func TestS3GetNotFoundMarkerDeduplicatedByCodeAndBodyFormat(t *testing.T) {
	clearS3NotFoundLogged()
	responses := []struct {
		ct   string
		body string
	}{
		{"text/html", `<html><body>proxy says no</body></html>`},
		{"application/xml", `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotFound</Code><Message>The resource you requested does not exist</Message></Error>`},
		{"application/xml", `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotFound</Code><Message>The resource you requested does not exist</Message></Error>`},
	}
	var idx int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := idx
		if i < len(responses)-1 {
			idx++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", responses[i].ct)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(responses[i].body))
	}))
	defer srv.Close()
	client := newS3NotFoundTestClient(t, srv.URL+"/bucket")

	hook := &s3LogCapture{}
	logger.AddHook(hook)
	for range responses {
		if _, err := client.Get(t.Context(), "chunks/0/0/1_0_4096", 0, -1); err == nil {
			t.Fatalf("Get() = nil error, want error")
		}
	}
	if got := hook.count(`code="NotFound" xml=false proven=false`); got != 1 {
		t.Fatalf("xml=false proven=false lines = %d, want 1", got)
	}
	if got := hook.count(`code="NotFound" xml=true proven=false`); got != 1 {
		t.Fatalf("xml=true proven=false lines = %d, want 1 (dedup key must include the body format)", got)
	}
}
