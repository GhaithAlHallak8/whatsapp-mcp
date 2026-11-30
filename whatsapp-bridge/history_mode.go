package main

// Message-history storage modes for store/messages.db.
//
//   disk      (default) plain SQLite file, unchanged behaviour.
//   memory    history lives only in RAM (SQLite memdb VFS); nothing is written to disk
//             and it is gone when the bridge stops.
//   encrypted history lives in RAM while running and is persisted as
//             store/messages.db.enc, encrypted with AES-256-GCM. It is written atomically
//             every minute when something changed, and on shutdown.
//
// Select with -history=<mode> or WHATSAPP_HISTORY=<mode>.
//
// Encryption key for "encrypted": WHATSAPP_HISTORY_KEY (a passphrase, stretched with
// PBKDF2-SHA256) if set; otherwise a random 256-bit key kept OUTSIDE store/, in
// <user config dir>/whatsapp-mcp/history.key (override: WHATSAPP_HISTORY_KEY_FILE), so a
// copy or backup of store/ alone cannot be decrypted.
//
// The memory and encrypted modes hold the whole history in RAM. SQLite caps an in-memory
// database at 1 GiB by default; use disk for histories approaching that size.
//
// Note: whatsmeow's session database (store/whatsapp.db) and downloaded media are not
// affected. The Python MCP server reads messages.db directly, so its history tools need
// -history=disk.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
)

const (
	historyModeDisk      = "disk"
	historyModeMemory    = "memory"
	historyModeEncrypted = "encrypted"

	historyPlainPath     = "store/messages.db"
	historyEncryptedPath = "store/messages.db.enc"

	// Shared in-memory database (memdb VFS): every pooled connection sees the same data.
	historyMemoryDSN = "file:/whatsapp-bridge-messages.db?vfs=memdb&_foreign_keys=on&_busy_timeout=5000"

	// SQLite's default memdb size cap is 1 GiB; refuse to load anything close to it
	// instead of failing later on inserts.
	historyMaxInMemoryBytes = 900 << 20

	historyFileMagic   = "WAMCPHIST1"
	historyKeyFromFile = byte(0)
	historyKeyFromPass = byte(1)

	historySaveInterval = time.Minute

	// OWASP 2023 recommendation for PBKDF2-HMAC-SHA256.
	historyPBKDF2Iterations = 600_000
)

var historyModeFlag = flag.String("history", "",
	"message history storage: disk (default), memory (RAM only, never written), or encrypted (AES-256-GCM at rest). Env: WHATSAPP_HISTORY")

func resolveHistoryMode(flagValue, envValue string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(flagValue))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(envValue))
	}
	if mode == "" {
		return historyModeDisk, nil
	}
	switch mode {
	case historyModeDisk, historyModeMemory, historyModeEncrypted:
		return mode, nil
	}
	return "", fmt.Errorf("unknown history mode %q (want disk, memory or encrypted)", mode)
}

// historyKeyFile is where the random key lives when no passphrase is given: outside
// store/ so that a copy of store/ is not enough to read the history.
func historyKeyFile() (string, error) {
	if p := strings.TrimSpace(os.Getenv("WHATSAPP_HISTORY_KEY_FILE")); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no user config dir for the history key (set WHATSAPP_HISTORY_KEY or WHATSAPP_HISTORY_KEY_FILE): %w", err)
	}
	return filepath.Join(dir, "whatsapp-mcp", "history.key"), nil
}

// historyStore owns the in-memory database for the memory and encrypted modes.
type historyStore struct {
	mode   string
	db     *sql.DB
	anchor *sql.Conn // keeps the memdb alive and is used for snapshots

	key          []byte
	salt         []byte
	keySource    byte
	lastSaved    int64  // PRAGMA data_version at last save
	importedFrom string // plaintext DB to delete once the first encrypted save is durable
	dropKeyFile  string // key file to delete after re-keying to a passphrase

	stop chan struct{}
	done chan struct{}
	mu   sync.Mutex
}

// openHistoryDB opens the message database for the configured mode. For disk it returns
// (db, nil); for the other modes it also returns the store that must be closed.
func openHistoryDB(mode string) (*sql.DB, *historyStore, error) {
	if mode == historyModeDisk {
		if _, err := os.Stat(historyEncryptedPath); err == nil {
			fmt.Printf("Warning: %s exists but history mode is disk; it is not loaded. "+
				"Run with -history=encrypted to use it.\n", historyEncryptedPath)
		}
		db, err := sql.Open("sqlite3", "file:"+historyPlainPath+"?_foreign_keys=on")
		return db, nil, err
	}

	db, err := sql.Open("sqlite3", historyMemoryDSN)
	if err != nil {
		return nil, nil, err
	}
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	db.SetMaxIdleConns(4)
	anchor, err := db.Conn(context.Background())
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("open in-memory history: %w", err)
	}
	h := &historyStore{mode: mode, db: db, anchor: anchor}

	switch mode {
	case historyModeMemory:
		if _, err := os.Stat(historyPlainPath); err == nil {
			fmt.Printf("Warning: history mode memory ignores the existing %s; the MCP server may still read "+
				"that stale copy. Delete it if you no longer need it.\n", historyPlainPath)
		}
	case historyModeEncrypted:
		if err := h.loadEncrypted(); err != nil {
			h.closeQuietly()
			_ = db.Close()
			return nil, nil, err
		}
	}
	return db, h, nil
}

// start begins periodic saving (encrypted mode). Call after the schema exists.
func (h *historyStore) start() error {
	if h == nil || h.mode != historyModeEncrypted {
		return nil
	}
	if err := h.save(true); err != nil {
		return err
	}
	if h.importedFrom != "" {
		// The encrypted copy is durable (file and directory synced); remove the plaintext.
		for _, p := range []string{h.importedFrom, h.importedFrom + "-wal", h.importedFrom + "-shm", h.importedFrom + "-journal"} {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				fmt.Printf("Warning: could not remove plaintext %s: %v\n", p, err)
			}
		}
		fmt.Printf("History: imported and removed plaintext %s; now stored encrypted in %s\n", h.importedFrom, historyEncryptedPath)
		h.importedFrom = ""
	}
	if h.dropKeyFile != "" {
		if err := os.Remove(h.dropKeyFile); err != nil && !os.IsNotExist(err) {
			fmt.Printf("Warning: could not remove old key file %s: %v\n", h.dropKeyFile, err)
		} else {
			fmt.Printf("History: re-encrypted with WHATSAPP_HISTORY_KEY; removed old key file %s\n", h.dropKeyFile)
		}
		h.dropKeyFile = ""
	}
	h.stop = make(chan struct{})
	h.done = make(chan struct{})
	go func() {
		defer close(h.done)
		t := time.NewTicker(historySaveInterval)
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				if err := h.save(false); err != nil {
					fmt.Printf("Warning: encrypted history save failed: %v\n", err)
				}
			}
		}
	}()
	return nil
}

// close does the final save (encrypted mode) and releases the in-memory database.
// Writes that land after the final save are lost, so stop writers first where possible.
func (h *historyStore) close() error {
	if h == nil {
		return nil
	}
	var err error
	if h.stop != nil {
		close(h.stop)
		<-h.done
		h.stop = nil
	}
	if h.mode == historyModeEncrypted && h.key != nil && h.anchor != nil {
		err = h.save(true)
	}
	h.closeQuietly()
	return err
}

func (h *historyStore) closeQuietly() {
	if h != nil && h.anchor != nil {
		_ = h.anchor.Close()
		h.anchor = nil
	}
}

// ---------------------------------------------------------------- encryption

func (h *historyStore) loadEncrypted() error {
	data, err := os.ReadFile(historyEncryptedPath)
	switch {
	case err == nil:
		plain, err := h.decrypt(data)
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", historyEncryptedPath, err)
		}
		if _, err := os.Stat(historyPlainPath); err == nil {
			fmt.Printf("Warning: both %s and plaintext %s exist; using the encrypted one. The MCP server may "+
				"still read the stale plaintext copy; delete it if it is no longer needed.\n",
				historyEncryptedPath, historyPlainPath)
		}
		if h.keySource == historyKeyFromFile && os.Getenv("WHATSAPP_HISTORY_KEY") != "" {
			// A passphrase was configured after the file was created with a key file:
			// switch to the passphrase; the first save re-encrypts and the key file is removed.
			if h.dropKeyFile, err = historyKeyFile(); err != nil {
				return err
			}
			if err := h.newKey(); err != nil {
				return err
			}
		}
		if len(plain) > historyMaxInMemoryBytes {
			return fmt.Errorf("history is %d MiB, too large for in-memory mode; use -history=disk", len(plain)>>20)
		}
		return h.restore(plain)
	case !os.IsNotExist(err):
		return err
	}

	// No encrypted file yet: new key, and import an existing plaintext DB if present.
	if err := h.newKey(); err != nil {
		return err
	}
	if fi, err := os.Stat(historyPlainPath); err == nil {
		if fi.Size() > historyMaxInMemoryBytes {
			return fmt.Errorf("%s is %d MiB, too large for in-memory mode; use -history=disk", historyPlainPath, fi.Size()>>20)
		}
		if err := h.importPlain(historyPlainPath); err != nil {
			return fmt.Errorf("import %s: %w", historyPlainPath, err)
		}
		h.importedFrom = historyPlainPath
	}
	return nil
}

func (h *historyStore) newKey() error {
	h.salt = make([]byte, 16)
	if _, err := rand.Read(h.salt); err != nil {
		return err
	}
	if pass := os.Getenv("WHATSAPP_HISTORY_KEY"); pass != "" {
		h.keySource = historyKeyFromPass
		return h.deriveFromPass(pass)
	}
	h.keySource = historyKeyFromFile
	return h.loadKeyFile(true)
}

func (h *historyStore) deriveFromPass(pass string) error {
	k, err := pbkdf2.Key(sha256.New, pass, h.salt, historyPBKDF2Iterations, 32)
	h.key = k
	return err
}

// loadKeyFile reads the random key; with create it makes one if missing. Decrypting an
// existing file never creates a key (that could only produce a wrong one).
func (h *historyStore) loadKeyFile(create bool) error {
	path, err := historyKeyFile()
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(path); err == nil {
		k, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(k) != 32 {
			return fmt.Errorf("%s is not a 64-character hex key", path)
		}
		h.key = k
		return nil
	} else if !os.IsNotExist(err) || !create {
		return fmt.Errorf("history key file %s: %w", path, err)
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(hex.EncodeToString(k)+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Printf("History: created encryption key %s (keep it; without it %s cannot be read)\n", path, historyEncryptedPath)
	h.key = k
	return nil
}

// File layout: magic | keySource(1) | salt(16) | nonce(12) | AES-256-GCM(ciphertext+tag).
// The header is authenticated as additional data.
func (h *historyStore) encrypt(plain []byte) ([]byte, error) {
	gcm, err := newGCM(h.key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	header := append(append([]byte(historyFileMagic), h.keySource), h.salt...)
	out := append(append(header, nonce...), gcm.Seal(nil, nonce, plain, header)...)
	return out, nil
}

func (h *historyStore) decrypt(data []byte) ([]byte, error) {
	hl := len(historyFileMagic) + 1 + 16
	if len(data) < hl+12+16 || string(data[:len(historyFileMagic)]) != historyFileMagic {
		return nil, errors.New("not an encrypted history file")
	}
	h.keySource = data[len(historyFileMagic)]
	h.salt = append([]byte(nil), data[len(historyFileMagic)+1:hl]...)
	switch h.keySource {
	case historyKeyFromPass:
		pass := os.Getenv("WHATSAPP_HISTORY_KEY")
		if pass == "" {
			return nil, errors.New("file was encrypted with a passphrase: set WHATSAPP_HISTORY_KEY")
		}
		if err := h.deriveFromPass(pass); err != nil {
			return nil, err
		}
	case historyKeyFromFile:
		if err := h.loadKeyFile(false); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown key source %d", h.keySource)
	}
	gcm, err := newGCM(h.key)
	if err != nil {
		return nil, err
	}
	nonce := data[hl : hl+gcm.NonceSize()]
	plain, err := gcm.Open(nil, nonce, data[hl+gcm.NonceSize():], data[:hl])
	if err != nil {
		return nil, errors.New("wrong key or corrupted file")
	}
	return plain, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// ----------------------------------------------------------------- snapshots

// save writes an encrypted snapshot if the database changed since the last save (or always if force).
func (h *historyStore) save(force bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.anchor == nil {
		return nil
	}
	snapshot, version, err := h.snapshot(force)
	if err != nil || snapshot == nil {
		return err
	}
	// Encrypting and writing happen after the read transaction ended, so writers are
	// never blocked by slow storage.
	enc, err := h.encrypt(snapshot)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(historyEncryptedPath, enc, 0o600); err != nil {
		return err
	}
	h.lastSaved = version
	return nil
}

// snapshot serializes the database inside a short read transaction so it can't include a
// half-finished write from another pooled connection. Returns nil if nothing changed.
func (h *historyStore) snapshot(force bool) ([]byte, int64, error) {
	ctx := context.Background()
	var version int64
	if err := h.anchor.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil {
		return nil, 0, err
	}
	if !force && version == h.lastSaved {
		return nil, version, nil
	}
	if _, err := h.anchor.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = h.anchor.ExecContext(ctx, "ROLLBACK")
		}
	}()
	if _, err := h.anchor.ExecContext(ctx, "SELECT count(*) FROM sqlite_master"); err != nil {
		return nil, 0, err
	}
	var snapshot []byte
	err := h.anchor.Raw(func(dc interface{}) error {
		c, ok := dc.(*sqlite3.SQLiteConn)
		if !ok {
			return errors.New("unexpected sqlite driver connection")
		}
		var err error
		snapshot, err = c.Serialize("main")
		return err
	})
	if err != nil {
		return nil, 0, fmt.Errorf("serialize history: %w", err)
	}
	if _, err := h.anchor.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, 0, err
	}
	committed = true
	return snapshot, version, nil
}

// restore loads a serialized database into the shared in-memory database.
func (h *historyStore) restore(serialized []byte) error {
	src, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	sc, err := src.Conn(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = sc.Close() }()
	if err := sc.Raw(func(dc interface{}) error {
		return dc.(*sqlite3.SQLiteConn).Deserialize(serialized, "main")
	}); err != nil {
		return fmt.Errorf("deserialize history: %w", err)
	}
	return h.copyFrom(sc)
}

func (h *historyStore) importPlain(path string) error {
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	sc, err := src.Conn(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = sc.Close() }()
	return h.copyFrom(sc)
}

// copyFrom replaces the in-memory database with the contents of src (SQLite backup API).
func (h *historyStore) copyFrom(src *sql.Conn) error {
	return h.anchor.Raw(func(dst interface{}) error {
		return src.Raw(func(s interface{}) error {
			b, err := dst.(*sqlite3.SQLiteConn).Backup("main", s.(*sqlite3.SQLiteConn), "main")
			if err != nil {
				return err
			}
			if _, err := b.Step(-1); err != nil {
				_ = b.Finish()
				return err
			}
			return b.Finish()
		})
	})
}

// writeFileAtomic writes via a synced temp file + rename, then syncs the directory so the
// rename itself survives a power loss.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
