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

// TestS3GetNotFoundCodeWithoutXMLBodyIsNotTyped — код NotFound (выведенный SDK
// из HTTP-статуса) даже при расширении перечня не доказывает отсутствие
// объекта без S3-XML тела: HTML-ответ прокси/неверного endpoint'а с тем же
// 404 не типизируется.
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
}
