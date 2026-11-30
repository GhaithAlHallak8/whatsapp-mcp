package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// isolate runs the test in a temp working dir with its own config dir for the key file.
func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	cfg := filepath.Join(dir, "config")
	t.Setenv("HOME", cfg)
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("WHATSAPP_HISTORY_KEY", "")
	t.Setenv("WHATSAPP_HISTORY_KEY_FILE", "")
	return dir
}

func newTestStore(t *testing.T, mode string) *MessageStore {
	t.Helper()
	t.Setenv("WHATSAPP_HISTORY", mode)
	s, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore(%s): %v", mode, err)
	}
	return s
}

func storeOne(t *testing.T, s *MessageStore, id, content string) {
	t.Helper()
	if err := s.StoreChat("123@s.whatsapp.net", "Test", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreMessage(id, "123@s.whatsapp.net", "123", content, time.Now(), false, "", "", "", nil, nil, nil, 0, ""); err != nil {
		t.Fatal(err)
	}
}

func countMessages(t *testing.T, s *MessageStore) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestResolveHistoryMode(t *testing.T) {
	cases := []struct{ flag, env, want string }{
		{"", "", "disk"}, {"", "memory", "memory"}, {"encrypted", "memory", "encrypted"}, {" Disk ", "", "disk"},
	}
	for _, c := range cases {
		if got, err := resolveHistoryMode(c.flag, c.env); err != nil || got != c.want {
			t.Errorf("resolveHistoryMode(%q,%q)=%q,%v want %q", c.flag, c.env, got, err, c.want)
		}
	}
	if _, err := resolveHistoryMode("bogus", ""); err == nil {
		t.Error("expected error for unknown mode")
	}
}

func TestMemoryHistoryWritesNothing(t *testing.T) {
	isolate(t)
	s := newTestStore(t, "memory")
	storeOne(t, s, "m1", "secret text")
	if n := countMessages(t, s); n != 1 {
		t.Fatalf("got %d messages", n)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{historyPlainPath, historyEncryptedPath} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s exists in memory mode", p)
		}
	}
}

func TestEncryptedHistoryRoundTrip(t *testing.T) {
	isolate(t)
	s := newTestStore(t, "encrypted")
	storeOne(t, s, "m1", "very secret text")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(historyPlainPath); err == nil {
		t.Fatal("plaintext messages.db written in encrypted mode")
	}
	raw, err := os.ReadFile(historyEncryptedPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("very secret text")) || bytes.Contains(raw, []byte("SQLite format")) {
		t.Fatal("encrypted file contains plaintext")
	}
	keyPath, _ := historyKeyFile()
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("key file not created at %s: %v", keyPath, err)
	}
	if abs, _ := filepath.Abs("store"); strings.HasPrefix(keyPath, abs) {
		t.Fatalf("key file %s is inside store/", keyPath)
	}
	s2 := newTestStore(t, "encrypted")
	defer func() { _ = s2.Close() }()
	var content string
	if err := s2.db.QueryRow("SELECT content FROM messages WHERE id='m1'").Scan(&content); err != nil || content != "very secret text" {
		t.Fatalf("after reload: %q, %v", content, err)
	}
}

func TestEncryptedHistoryNeedsItsKey(t *testing.T) {
	isolate(t)
	s := newTestStore(t, "encrypted")
	storeOne(t, s, "m1", "hello")
	_ = s.Close()
	keyPath, _ := historyKeyFile()
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSAPP_HISTORY", "encrypted")
	if s, err := NewMessageStore(); err == nil {
		_ = s.Close()
		t.Fatal("opened without the key file (a new key must never be invented for existing data)")
	}
}

func TestEncryptedHistoryPassphrase(t *testing.T) {
	isolate(t)
	t.Setenv("WHATSAPP_HISTORY_KEY", "correct horse")
	s := newTestStore(t, "encrypted")
	storeOne(t, s, "m1", "hello")
	_ = s.Close()
	if keyPath, _ := historyKeyFile(); fileExists(keyPath) {
		t.Error("key file created although a passphrase was given")
	}
	t.Setenv("WHATSAPP_HISTORY_KEY", "wrong")
	t.Setenv("WHATSAPP_HISTORY", "encrypted")
	if s, err := NewMessageStore(); err == nil {
		_ = s.Close()
		t.Fatal("opened with the wrong passphrase")
	}
}

func TestEncryptedHistoryRekeysToPassphrase(t *testing.T) {
	isolate(t)
	s := newTestStore(t, "encrypted")
	storeOne(t, s, "m1", "hello")
	_ = s.Close()
	keyPath, _ := historyKeyFile()

	t.Setenv("WHATSAPP_HISTORY_KEY", "new passphrase")
	s2 := newTestStore(t, "encrypted")
	_ = s2.Close()
	if fileExists(keyPath) {
		t.Fatal("old key file kept after switching to a passphrase")
	}
	s3 := newTestStore(t, "encrypted") // must open with the passphrase alone
	defer func() { _ = s3.Close() }()
	if n := countMessages(t, s3); n != 1 {
		t.Fatalf("after re-key: %d messages", n)
	}
}

func TestEncryptedHistoryImportsPlaintext(t *testing.T) {
	isolate(t)
	s := newTestStore(t, "disk")
	storeOne(t, s, "old", "from the plain db")
	_ = s.Close()
	s2 := newTestStore(t, "encrypted")
	if n := countMessages(t, s2); n != 1 {
		t.Fatalf("imported %d messages, want 1", n)
	}
	_ = s2.Close()
	if fileExists(historyPlainPath) {
		t.Fatal("plaintext messages.db not removed after import")
	}
}

// Saves must not make concurrent writes fail.
func TestEncryptedHistorySaveDoesNotBlockWriters(t *testing.T) {
	isolate(t)
	s := newTestStore(t, "encrypted")
	defer func() { _ = s.Close() }()
	if err := s.StoreChat("123@s.whatsapp.net", "Test", time.Now()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				err := s.StoreMessage(fmt.Sprintf("w%d-%d", w, i), "123@s.whatsapp.net", "123", "x", time.Now(), false, "", "", "", nil, nil, nil, 0, "")
				if err != nil {
					errs <- err
				}
			}
		}(w)
	}
	for i := 0; i < 20; i++ {
		if err := s.history.save(true); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("write failed during save: %v", err)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
