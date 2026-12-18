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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/utils"
)

// mutate_test_job_number: 6
func TestNotFoundErrorChain(t *testing.T) {
	cause := errors.New("NoSuchKey")
	wrapped := fmt.Errorf("get chunks/0/0/1_0_4096: %w", notFound("chunks/0/0/1_0_4096", http.StatusNotFound, "NoSuchKey", cause))

	if !errors.Is(wrapped, utils.ErrObjectNotFound) {
		t.Fatalf("wrapped error does not satisfy utils.ErrObjectNotFound: %v", wrapped)
	}
	var nf *NotFoundError
	if !errors.As(wrapped, &nf) {
		t.Fatalf("wrapped error is not *NotFoundError: %v", wrapped)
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
	if !errors.Is(nf, cause) {
		t.Fatalf("Unwrap() does not expose the original error: %v", nf)
	}
	if nf.Unwrap() != cause {
		t.Fatalf("Unwrap() = %v, want %v", nf.Unwrap(), cause)
	}
	if errors.Is(nf, os.ErrNotExist) {
		t.Fatalf("NotFoundError must not satisfy os.ErrNotExist")
	}
}

func TestRestfulStorageGetStatusClassification(t *testing.T) {
	cases := []struct {
		status     int
		notFound   bool
		wantStatus int
	}{
		{status: http.StatusNotFound, notFound: true, wantStatus: http.StatusNotFound},
		{status: http.StatusForbidden},
		{status: http.StatusInternalServerError},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte("error body"))
		}))
		storage := &RestfulStorage{
			endpoint: srv.URL,
			signer:   func(*http.Request, string, string, string) {},
		}
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			_, err := storage.Get(t.Context(), "chunks/missing", 0, -1)
			if err == nil {
				t.Fatalf("Get() = nil error, want error for status %d", c.status)
			}
			var nf *NotFoundError
			if c.notFound {
				if !errors.Is(err, utils.ErrObjectNotFound) {
					t.Fatalf("404 must satisfy utils.ErrObjectNotFound, got %v", err)
				}
				if !errors.As(err, &nf) {
					t.Fatalf("404 must be *NotFoundError, got %T", err)
				}
				if nf.Status != c.wantStatus {
					t.Fatalf("Status = %d, want %d", nf.Status, c.wantStatus)
				}
				if nf.Key != "chunks/missing" {
					t.Fatalf("Key = %q, want %q", nf.Key, "chunks/missing")
				}
			} else {
				if errors.Is(err, utils.ErrObjectNotFound) {
					t.Fatalf("status %d must not satisfy utils.ErrObjectNotFound, got %v", c.status, err)
				}
				if errors.As(err, &nf) {
					t.Fatalf("status %d must not be *NotFoundError, got %v", c.status, err)
				}
			}
		})
		srv.Close()
	}
}

func TestMemGetMissingKeyIsTypedNotFound(t *testing.T) {
	mem, err := CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatalf("CreateStorage(mem) error = %v", err)
	}
	if err := mem.Put(t.Context(), "chunks/0/0/1_0_4096", strings.NewReader("data")); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	_, err = mem.Get(t.Context(), "chunks/0/0/2_0_4096", 0, -1)
	if !errors.Is(err, utils.ErrObjectNotFound) {
		t.Fatalf("Get() of missing key must satisfy utils.ErrObjectNotFound, got %v", err)
	}
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("Get() of missing key must be *NotFoundError, got %T", err)
	}
	if nf.Key != "chunks/0/0/2_0_4096" {
		t.Fatalf("Key = %q, want %q", nf.Key, "chunks/0/0/2_0_4096")
	}
	_, err = mem.Head(t.Context(), "chunks/0/0/2_0_4096")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Head() of missing key must remain os.ErrNotExist, got %v", err)
	}
}
