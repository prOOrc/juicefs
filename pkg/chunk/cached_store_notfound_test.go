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

package chunk

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

// mutate_test_job_number: 8
type nfStore struct {
	object.ObjectStorage
	cnt   int32
	typed bool
}

func (s *nfStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	atomic.AddInt32(&s.cnt, 1)
	if s.typed {
		return nil, &object.NotFoundError{Key: key, Status: 404, Err: errors.New("NoSuchKey")}
	}
	return nil, errors.New("get failed: internal error")
}

func nfNotFoundTestConf(t *testing.T) Config {
	t.Helper()
	conf := defaultConf
	conf.CacheSize = 0
	conf.CacheDir = "memory"
	_ = os.RemoveAll(filepath.Join(os.TempDir(), "diskCache-notfound"))
	return conf
}

func TestStoreLoadNotFoundTyped(t *testing.T) {
	s := &nfStore{typed: true}
	cs := NewCachedStore(s, nfNotFoundTestConf(t), nil).(*cachedStore)

	p := NewPage(nil)
	defer p.Release()
	err := cs.load(context.Background(), "chunks/0/0/1_0_4096", p, false, false)
	require.Error(t, err)
	require.True(t, errors.Is(err, utils.ErrObjectNotFound), "load must keep the not-found type, got %v", err)
	require.Equal(t, int32(1), atomic.LoadInt32(&s.cnt), "load must do exactly one GET")

	ct := NewOffPage(defaultConf.BlockSize)
	defer ct.Release()
	err = cs.loadCiphertext(context.Background(), "chunks/0/0/2_0_4096", ct, false)
	require.Error(t, err)
	require.True(t, errors.Is(err, utils.ErrObjectNotFound), "loadCiphertext must keep the not-found type, got %v", err)
	require.Equal(t, int32(2), atomic.LoadInt32(&s.cnt), "loadCiphertext must do exactly one more GET")
}

func TestReadAtRangeNotFoundNoFullReadFallback(t *testing.T) {
	s := &nfStore{typed: true}
	store := NewCachedStore(s, nfNotFoundTestConf(t), nil)

	page := NewPage(make([]byte, 100))
	defer page.Release()
	reader := store.NewReader(1, 1<<20)
	_, err := reader.ReadAt(context.Background(), page, 100)
	require.Error(t, err)
	require.True(t, errors.Is(err, utils.ErrObjectNotFound), "range read must keep the not-found type, got %v", err)
	require.Equal(t, int32(1), atomic.LoadInt32(&s.cnt), "no fallback full GET after typed 404")
}

func TestReadAtKeepsFallbackForOtherErrors(t *testing.T) {
	s := &nfStore{}
	store := NewCachedStore(s, nfNotFoundTestConf(t), nil)

	page := NewPage(make([]byte, 100))
	defer page.Release()
	reader := store.NewReader(1, 1<<20)
	_, err := reader.ReadAt(context.Background(), page, 100)
	require.Error(t, err)
	require.False(t, errors.Is(err, utils.ErrObjectNotFound), "untyped error must stay untyped, got %v", err)
	require.Equal(t, int32(2), atomic.LoadInt32(&s.cnt), "untyped range-GET error must fall back to a full GET")
}
