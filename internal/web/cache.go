package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"
)

// produceTimeout bounds work shared by several requests, which no one
// request's cancellation may end.
const produceTimeout = 30 * time.Second

// maxEntries bounds the copies kept, since searches make addresses without
// limit. Beyond it, further addresses are answered without sharing.
const maxEntries = 10000

// ResponseCache serves the responses pages poll. All requests for one address
// share a copy for a short time, so the database is read no more often with
// many watchers than with one, and an unchanged copy is not sent again.
type ResponseCache struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]*cacheEntry
	swept   time.Time
}

type cacheEntry struct {
	// mu makes concurrent requests wait for one producer.
	mu      sync.Mutex
	expires time.Time
	body    []byte
	etag    string

	// lastUsed is guarded by ResponseCache.mu.
	lastUsed time.Time
}

// NewResponseCache returns a cache that reuses a response for ttl.
func NewResponseCache(ttl time.Duration) *ResponseCache {
	return &ResponseCache{ttl: ttl, now: time.Now, entries: map[string]*cacheEntry{}}
}

// httpError is a failure with the status it should be reported as.
type httpError struct {
	status  int
	message string
}

func (e httpError) Error() string { return e.message }

func (c *ResponseCache) entry(key string) *cacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	// Drop what nobody is watching any more.
	if idle := 30 * c.ttl; now.Sub(c.swept) > idle {
		for other, entry := range c.entries {
			if now.Sub(entry.lastUsed) > idle {
				delete(c.entries, other)
			}
		}
		c.swept = now
	}
	entry := c.entries[key]
	if entry == nil {
		entry = &cacheEntry{}
		if len(c.entries) < maxEntries {
			c.entries[key] = entry
		}
	}
	entry.lastUsed = now
	return entry
}

// forget drops every copy, so that a change made here shows at once.
func (c *ResponseCache) forget() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]*cacheEntry{}
}

func (c *ResponseCache) load(ctx context.Context, key string, produce func(context.Context) (any, error)) ([]byte, string, error) {
	if c == nil {
		return encodeResponse(ctx, produce)
	}
	entry := c.entry(key)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if c.now().Before(entry.expires) {
		return entry.body, entry.etag, nil
	}
	shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), produceTimeout)
	defer cancel()
	// Failures are not kept: the next request tries again.
	body, etag, err := encodeResponse(shared, produce)
	if err != nil {
		return nil, "", err
	}
	entry.body, entry.etag, entry.expires = body, etag, c.now().Add(c.ttl)
	return body, etag, nil
}

func encodeResponse(ctx context.Context, produce func(context.Context) (any, error)) ([]byte, string, error) {
	value, err := produce(ctx)
	if err != nil {
		return nil, "", err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(body)
	return body, `"` + hex.EncodeToString(sum[:16]) + `"`, nil
}

// writeShared answers a polled request from the shared copy of its response.
func (h Handler) writeShared(writer http.ResponseWriter, request *http.Request, produce func(context.Context) (any, error)) {
	h.Cache.serve(writer, request, produce)
}

func (c *ResponseCache) serve(writer http.ResponseWriter, request *http.Request, produce func(context.Context) (any, error)) {
	body, etag, err := c.load(request.Context(), request.URL.RequestURI(), produce)
	if err != nil {
		status := http.StatusInternalServerError
		if reported, ok := errors.AsType[httpError](err); ok {
			status = reported.status
		}
		http.Error(writer, err.Error(), status)
		return
	}
	writer.Header().Set("ETag", etag)
	writer.Header().Set("Cache-Control", "no-cache")
	if request.Header.Get("If-None-Match") == etag {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(body)
}
