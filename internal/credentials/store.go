package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	keyFile    = "master.key"
	keyBytes   = 32
	storeVer   = 1
	fileMode   = 0o600
	envKeyHint = "set the master key variable or restore the key file"
)

// KeySource tells the store where the master key may come from. Names come
// from internal/product so the caller owns them.
type KeySource struct {
	EnvKey     string // name of the variable holding the base64 key
	EnvKeyFile string // name of the variable naming a key file
	// KeyFile is a key file path, used instead of the workspace master.key.
	KeyFile string
	// Strict makes the store use only EnvKey and KeyFile: it never reads or
	// creates the workspace's shared master.key. A store with its own key sets it.
	Strict bool
	Lookup func(string) (string, bool)
}

// ErrNotSet means no value is stored for a reference.
var ErrNotSet = errors.New("no value is set")

type entry struct {
	Nonce string `json:"nonce"`
	Data  string `json:"data"`
}

type storeDoc struct {
	Version int              `json:"version"`
	Entries map[string]entry `json:"entries"`
}

// Store is the built-in provider: values encrypted with AES-GCM in a file in
// the workspace, outside Git and outside the rebuildable database. Each entry
// is bound to its reference, so entries cannot be swapped.
type Store struct {
	dir  string
	name string
	src  KeySource
	mu   sync.Mutex
}

// OpenStore returns the built-in store called name, kept in its own file in dir
// (the workspace). It reads nothing yet.
func OpenStore(dir, name string, src KeySource) *Store {
	if src.Lookup == nil {
		src.Lookup = os.LookupEnv
	}
	return &Store{dir: dir, name: name, src: src}
}

func (s *Store) storePath() string { return filepath.Join(s.dir, "credentials-"+s.name+".json") }

// keyPath is where the key file lives, or "" when this store has its own key
// and no file for it.
func (s *Store) keyPath() string {
	if s.src.KeyFile != "" {
		return s.src.KeyFile
	}
	if s.src.Strict {
		return ""
	}
	return filepath.Join(s.dir, keyFile)
}

func decodeKey(text, from string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil || len(key) != keyBytes {
		return nil, fmt.Errorf("master key from %s must be %d bytes, base64-encoded", from, keyBytes)
	}
	return key, nil
}

// findKey returns the key from the environment, a named file or the workspace
// key file. ok is false when none exists; a key that exists but is malformed
// is an error.
func (s *Store) findKey() (key []byte, ok bool, err error) {
	if s.src.EnvKey != "" {
		if v, set := s.src.Lookup(s.src.EnvKey); set && v != "" {
			key, err = decodeKey(v, s.src.EnvKey)
			return key, err == nil, err
		}
	}
	path := s.keyPath()
	from := keyFile
	if s.src.KeyFile != "" {
		from = s.src.KeyFile
	}
	if s.src.EnvKeyFile != "" && !s.src.Strict {
		if v, set := s.src.Lookup(s.src.EnvKeyFile); set && v != "" {
			path, from = v, s.src.EnvKeyFile
		}
	}
	if path == "" {
		return nil, false, nil
	}
	text, readErr := os.ReadFile(path)
	if errors.Is(readErr, os.ErrNotExist) {
		return nil, false, nil
	}
	if readErr != nil {
		return nil, false, fmt.Errorf("read master key %s: %w", path, readErr)
	}
	key, err = decodeKey(string(text), from)
	return key, err == nil, err
}

func (s *Store) readDoc() (storeDoc, bool, error) {
	data, err := os.ReadFile(s.storePath())
	if errors.Is(err, os.ErrNotExist) {
		return storeDoc{Version: storeVer, Entries: map[string]entry{}}, false, nil
	}
	if err != nil {
		return storeDoc{}, false, fmt.Errorf("read credential store: %w", err)
	}
	var doc storeDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return storeDoc{}, false, fmt.Errorf("credential store %s is corrupt: %w", s.storePath(), err)
	}
	if doc.Version != storeVer {
		return storeDoc{}, false, fmt.Errorf("credential store version %d is not supported", doc.Version)
	}
	if doc.Entries == nil {
		doc.Entries = map[string]entry{}
	}
	return doc, true, nil
}

func (s *Store) writeDoc(doc storeDoc) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, filepath.Base(s.storePath())+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(fileMode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.storePath())
}

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// missingKeyError is returned when a store holds values but no key can be
// found. The values cannot be recovered without the key.
func (s *Store) missingKeyError() error {
	return fmt.Errorf("credential store %s exists but its master key was not found (%s); "+
		"without that key the stored values cannot be recovered, and a new key will not be generated over them",
		s.storePath(), envKeyHint)
}

// Resolve decrypts the value stored under ref. Reading never creates a key or a store.
func (s *Store) Resolve(ref string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _, err := s.readDoc()
	if err != nil {
		return "", err
	}
	e, has := doc.Entries[ref]
	if !has {
		return "", fmt.Errorf("%q: %w (use `secret set`)", ref, ErrNotSet)
	}
	key, ok, err := s.findKey()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", s.missingKeyError()
	}
	return decrypt(key, ref, e)
}

func decrypt(key []byte, ref string, e entry) (string, error) {
	aead, err := gcm(key)
	if err != nil {
		return "", err
	}
	nonce, err1 := base64.StdEncoding.DecodeString(e.Nonce)
	data, err2 := base64.StdEncoding.DecodeString(e.Data)
	if err1 != nil || err2 != nil || len(nonce) != aead.NonceSize() {
		return "", fmt.Errorf("stored value for %q is corrupt", ref)
	}
	plain, err := aead.Open(nil, nonce, data, []byte(ref))
	if err != nil {
		return "", fmt.Errorf("cannot decrypt %q: the master key does not match the store", ref)
	}
	return string(plain), nil
}

// Set encrypts and stores value under ref. It generates a key file only when
// neither a key nor a store exists yet; if a store exists without a key it fails.
func (s *Store) Set(ref, value string) error {
	if ref == "" {
		return errors.New("empty credential reference")
	}
	if value == "" {
		return errors.New("refusing to store an empty value")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, exists, err := s.readDoc()
	if err != nil {
		return err
	}
	key, ok, err := s.findKey()
	if err != nil {
		return err
	}
	if !ok {
		if exists && len(doc.Entries) > 0 {
			return s.missingKeyError()
		}
		if key, err = s.generateKey(); err != nil {
			return err
		}
	}
	aead, err := gcm(key)
	if err != nil {
		return err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := aead.Seal(nil, nonce, []byte(value), []byte(ref))
	doc.Entries[ref] = entry{
		Nonce: base64.StdEncoding.EncodeToString(nonce),
		Data:  base64.StdEncoding.EncodeToString(sealed),
	}
	return s.writeDoc(doc)
}

// generateKey writes a new owner-only key file. It never overwrites one.
func (s *Store) generateKey() ([]byte, error) {
	if s.keyPath() == "" {
		return nil, fmt.Errorf("credential store %q has its own key, and none was found: set the variable that key.env names to a base64 key of %d bytes", s.name, keyBytes)
	}
	key := make([]byte, keyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(s.keyPath()), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.keyPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return nil, fmt.Errorf("create master key file: %w", err)
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		return nil, err
	}
	return key, f.Close()
}

// Delete removes the value under ref. Deleting a value that is not set is an error.
func (s *Store) Delete(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _, err := s.readDoc()
	if err != nil {
		return err
	}
	if _, has := doc.Entries[ref]; !has {
		return fmt.Errorf("%q: %w", ref, ErrNotSet)
	}
	delete(doc.Entries, ref)
	return s.writeDoc(doc)
}

// Remove deletes the store with all its values. Its key stays, because other
// stores may use it.
func (s *Store) Remove() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.storePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove credential store: %w", err)
	}
	return nil
}

// Files are the store's own file and its key file, whether they exist or not.
func (s *Store) Files() []string { return []string{s.storePath(), s.keyPath()} }

// Refs lists the references that have a value. It reads no values and needs no key.
func (s *Store) Refs() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _, err := s.readDoc()
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(doc.Entries))
	for r := range doc.Entries {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	return refs, nil
}
