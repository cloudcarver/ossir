package store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type MemoryStore struct {
	mu      sync.RWMutex
	objects map[string]memoryObject
	baseURL string
}

type memoryObject struct {
	body []byte
	info ObjectInfo
}

func NewMemoryStore(baseURL string) *MemoryStore {
	if baseURL == "" {
		baseURL = "https://objects.example.invalid"
	}
	return &MemoryStore{
		objects: make(map[string]memoryObject),
		baseURL: strings.TrimRight(baseURL, "/"),
	}
}

func (s *MemoryStore) Get(_ context.Context, key string) (GetResult, error) {
	s.mu.RLock()
	obj, ok := s.objects[key]
	s.mu.RUnlock()
	if !ok {
		return GetResult{}, ErrNotFound
	}

	return GetResult{
		Body: io.NopCloser(bytes.NewReader(bytes.Clone(obj.body))),
		Info: obj.info,
	}, nil
}

func (s *MemoryStore) Head(_ context.Context, key string) (ObjectInfo, error) {
	s.mu.RLock()
	obj, ok := s.objects[key]
	s.mu.RUnlock()
	if !ok {
		return ObjectInfo{}, ErrNotFound
	}
	return obj.info, nil
}

func (s *MemoryStore) Put(_ context.Context, key string, body io.Reader, size int64, opts PutOptions) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if size >= 0 && int64(len(data)) != size {
		return fmt.Errorf("size mismatch: got %d bytes, expected %d", len(data), size)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if opts.NoOverwrite {
		if _, exists := s.objects[key]; exists {
			return ErrAlreadyExists
		}
	}

	now := time.Now().UTC()
	s.objects[key] = memoryObject{
		body: bytes.Clone(data),
		info: ObjectInfo{
			Key:          key,
			Size:         int64(len(data)),
			ContentType:  opts.ContentType,
			LastModified: now,
		},
	}
	return nil
}

func (s *MemoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *MemoryStore) Exists(_ context.Context, key string) (bool, error) {
	s.mu.RLock()
	_, ok := s.objects[key]
	s.mu.RUnlock()
	return ok, nil
}

func (s *MemoryStore) List(_ context.Context, prefix string, opts ListOptions) (ListPage, error) {
	s.mu.RLock()
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	s.mu.RUnlock()

	sort.Strings(keys)
	start := 0
	if opts.Continuation != "" {
		for i, key := range keys {
			if key > opts.Continuation {
				start = i
				break
			}
			if i == len(keys)-1 {
				start = len(keys)
			}
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = len(keys)
	}

	end := start + limit
	next := ""
	if end < len(keys) {
		next = keys[end-1]
	} else {
		end = len(keys)
	}

	objects := make([]ObjectInfo, 0, max(0, end-start))
	s.mu.RLock()
	for _, key := range keys[start:end] {
		objects = append(objects, s.objects[key].info)
	}
	s.mu.RUnlock()

	return ListPage{
		Objects:          objects,
		NextContinuation: next,
	}, nil
}

func (s *MemoryStore) SignedGetURL(_ context.Context, key string, expiry time.Duration) (string, error) {
	if expiry <= 0 {
		expiry = 15 * time.Minute
	}
	return fmt.Sprintf("%s/%s?expires=%d", s.baseURL, url.PathEscape(key), time.Now().UTC().Add(expiry).Unix()), nil
}
