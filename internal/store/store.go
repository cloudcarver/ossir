package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"
)

var (
	ErrNotFound      = errors.New("object not found")
	ErrAlreadyExists = errors.New("object already exists")
	ErrUnsupported   = errors.New("operation unsupported")
)

type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         string
	ContentType  string
	LastModified time.Time
}

type GetResult struct {
	Body io.ReadCloser
	Info ObjectInfo
}

type PutOptions struct {
	ContentType        string
	ContentDisposition string
	CacheControl       string
	Metadata           map[string]string
	NoOverwrite        bool
}

type ListOptions struct {
	Limit        int
	Continuation string
}

type ListPage struct {
	Objects          []ObjectInfo
	NextContinuation string
}

type ObjectStore interface {
	Get(ctx context.Context, key string) (GetResult, error)
	Head(ctx context.Context, key string) (ObjectInfo, error)
	Put(ctx context.Context, key string, body io.Reader, size int64, opts PutOptions) error
	Delete(ctx context.Context, key string) error
	Exists(ctx context.Context, key string) (bool, error)
	List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error)
	SignedGetURL(ctx context.Context, key string, expiry time.Duration) (string, error)
}

func PutBytes(ctx context.Context, st ObjectStore, key string, body []byte, opts PutOptions) error {
	return st.Put(ctx, key, bytes.NewReader(body), int64(len(body)), opts)
}

func ReadAll(ctx context.Context, st ObjectStore, key string) ([]byte, ObjectInfo, error) {
	result, err := st.Get(ctx, key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	defer result.Body.Close()

	data, err := io.ReadAll(result.Body)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	return data, result.Info, nil
}

func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

func IsAlreadyExists(err error) bool {
	return errors.Is(err, ErrAlreadyExists)
}
