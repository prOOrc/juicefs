//go:build !noredis
// +build !noredis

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

package meta

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChrootSubdirCanonicalForm(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"sub", "/sub"},
		{"/sub", "/sub"},
		{"/sub/", "/sub"},
		{"/", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := canonicalSubdir(c.in); got != c.want {
			t.Errorf("canonicalSubdir(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestChrootedMkdirPublishesSubdir(t *testing.T) {
	m := newTestRedisMetaWithOutbox(t, 7, "test:outbox:chroot")
	ctx := Background()

	var subIno Ino
	if st := m.Mkdir(ctx, RootInode, "sub", 0777, 022, 0, &subIno, nil); st != 0 {
		t.Fatalf("mkdir sub: %s", st)
	}
	if st := m.Chroot(ctx, "sub"); st != 0 {
		t.Fatalf("chroot sub: %s", st)
	}
	if m.conf.Subdir != "/sub" {
		t.Fatalf("expected conf.Subdir /sub after Chroot, got %q", m.conf.Subdir)
	}

	var aIno Ino
	if st := m.Mkdir(ctx, RootInode, "a", 0777, 022, 0, &aIno, nil); st != 0 {
		t.Fatalf("mkdir sub/a: %s", st)
	}

	events := readOutboxEvents(t, m, "test:outbox:chroot")
	ev := findOutboxEvent(events, DirCreated, aIno)
	if ev == nil {
		t.Fatalf("expected DirCreated event for inode %d, got: %+v", aIno, events)
	}
	if ev.Subdir != "/sub" {
		t.Errorf("expected subdir /sub, got %q", ev.Subdir)
	}
	if ev.Path != "/a" {
		t.Errorf("expected path /a, got %q", ev.Path)
	}
}

func TestChrootedCreatePublishesSubdir(t *testing.T) {
	m := newTestRedisMetaWithOutbox(t, 7, "test:outbox:chroot")
	ctx := Background()

	var subIno Ino
	if st := m.Mkdir(ctx, RootInode, "sub", 0777, 022, 0, &subIno, nil); st != 0 {
		t.Fatalf("mkdir sub: %s", st)
	}
	if st := m.Chroot(ctx, "sub"); st != 0 {
		t.Fatalf("chroot sub: %s", st)
	}

	var fIno Ino
	if st := m.Mknod(ctx, RootInode, "f", TypeFile, 0644, 022, 0, "", &fIno, nil); st != 0 {
		t.Fatalf("mknod sub/f: %s", st)
	}

	events := readOutboxEvents(t, m, "test:outbox:chroot")
	ev := findOutboxEvent(events, FileCreated, fIno)
	if ev == nil {
		t.Fatalf("expected FileCreated event for inode %d, got: %+v", fIno, events)
	}
	if ev.Subdir != "/sub" {
		t.Errorf("expected subdir /sub, got %q", ev.Subdir)
	}
	if ev.Path != "/f" {
		t.Errorf("expected path /f, got %q", ev.Path)
	}
}

func TestChrootedRenamePublishesSubdirBothPaths(t *testing.T) {
	m := newTestRedisMetaWithOutbox(t, 7, "test:outbox:chroot")
	ctx := Background()

	var subIno Ino
	if st := m.Mkdir(ctx, RootInode, "sub", 0777, 022, 0, &subIno, nil); st != 0 {
		t.Fatalf("mkdir sub: %s", st)
	}
	if st := m.Chroot(ctx, "sub"); st != 0 {
		t.Fatalf("chroot sub: %s", st)
	}

	var aIno, bIno Ino
	if st := m.Mkdir(ctx, RootInode, "a", 0777, 022, 0, &aIno, nil); st != 0 {
		t.Fatalf("mkdir sub/a: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "b", 0777, 022, 0, &bIno, nil); st != 0 {
		t.Fatalf("mkdir sub/b: %s", st)
	}
	if st := m.Rename(ctx, RootInode, "a", RootInode, "b", 0, nil, nil); st != 0 {
		t.Fatalf("rename sub/a -> sub/b: %s", st)
	}

	events := readOutboxEvents(t, m, "test:outbox:chroot")
	ev := findOutboxEvent(events, DirMoved, aIno)
	if ev == nil {
		t.Fatalf("expected DirMoved event for inode %d, got: %+v", aIno, events)
	}
	if ev.Subdir != "/sub" {
		t.Errorf("expected subdir /sub, got %q", ev.Subdir)
	}
	if ev.OldPath != "/a" {
		t.Errorf("expected old_path /a, got %q", ev.OldPath)
	}
	if ev.Path != "/b" {
		t.Errorf("expected path /b, got %q", ev.Path)
	}
}

func TestRootWriterOmitsSubdir(t *testing.T) {
	m := newTestRedisMetaWithOutbox(t, 7, "test:outbox:chroot")
	ctx := Background()

	var topIno Ino
	if st := m.Mkdir(ctx, RootInode, "top", 0777, 022, 0, &topIno, nil); st != 0 {
		t.Fatalf("mkdir top: %s", st)
	}

	events := readOutboxEvents(t, m, "test:outbox:chroot")
	ev := findOutboxEvent(events, DirCreated, topIno)
	if ev == nil {
		t.Fatalf("expected DirCreated event for inode %d, got: %+v", topIno, events)
	}
	if ev.Subdir != "" {
		t.Errorf("expected empty subdir for volume-root writer, got %q", ev.Subdir)
	}
	if ev.Path != "/top" {
		t.Errorf("expected volume-absolute path /top, got %q", ev.Path)
	}
	// The volume-root writer JSON must not carry the subdir key at all
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if strings.Contains(string(data), "subdir") {
		t.Errorf("expected subdir key omitted in volume-root writer JSON: %s", data)
	}
}
