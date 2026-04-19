package store

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	osssdk "github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type OSSConfig struct {
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	Region          string
	AuthVersion     string
}

type OSSStore struct {
	bucket *osssdk.Bucket
}

func NewOSSStore(cfg OSSConfig) (*OSSStore, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("oss endpoint is required")
	}
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("oss bucket is required")
	}

	options := make([]osssdk.ClientOption, 0, 3)
	if cfg.SecurityToken != "" {
		options = append(options, osssdk.SecurityToken(cfg.SecurityToken))
	}
	if cfg.Region != "" {
		options = append(options, osssdk.Region(cfg.Region))
	}
	switch strings.ToLower(cfg.AuthVersion) {
	case "", "v1":
	case "v2":
		options = append(options, osssdk.AuthVersion(osssdk.AuthV2))
	case "v4":
		options = append(options, osssdk.AuthVersion(osssdk.AuthV4))
	default:
		return nil, fmt.Errorf("unsupported oss auth version %q", cfg.AuthVersion)
	}

	client, err := osssdk.New(cfg.Endpoint, cfg.AccessKeyID, cfg.AccessKeySecret, options...)
	if err != nil {
		return nil, err
	}

	bucket, err := client.Bucket(cfg.Bucket)
	if err != nil {
		return nil, err
	}

	return &OSSStore{bucket: bucket}, nil
}

func (s *OSSStore) Get(ctx context.Context, key string) (GetResult, error) {
	info, err := s.Head(ctx, key)
	if err != nil {
		return GetResult{}, err
	}

	reader, err := s.bucket.GetObject(key, osssdk.WithContext(ctx))
	if err != nil {
		return GetResult{}, normalizeOSSError(err)
	}

	return GetResult{
		Body: reader,
		Info: info,
	}, nil
}

func (s *OSSStore) Head(ctx context.Context, key string) (ObjectInfo, error) {
	headers, err := s.bucket.GetObjectDetailedMeta(key, osssdk.WithContext(ctx))
	if err != nil {
		return ObjectInfo{}, normalizeOSSError(err)
	}

	size, _ := strconv.ParseInt(firstHeader(headers, "Content-Length"), 10, 64)
	lastModified := parseHTTPTime(firstHeader(headers, "Last-Modified"))

	return ObjectInfo{
		Key:          key,
		Size:         size,
		ETag:         strings.Trim(firstHeader(headers, "ETag", "Etag"), `"`),
		ContentType:  firstHeader(headers, "Content-Type"),
		LastModified: lastModified,
	}, nil
}

func (s *OSSStore) Put(ctx context.Context, key string, body io.Reader, size int64, opts PutOptions) error {
	options := []osssdk.Option{
		osssdk.WithContext(ctx),
		osssdk.ContentLength(size),
	}
	if opts.ContentType != "" {
		options = append(options, osssdk.ContentType(opts.ContentType))
	}
	if opts.ContentDisposition != "" {
		options = append(options, osssdk.ContentDisposition(opts.ContentDisposition))
	}
	if opts.CacheControl != "" {
		options = append(options, osssdk.CacheControl(opts.CacheControl))
	}
	if opts.NoOverwrite {
		options = append(options, osssdk.ForbidOverWrite(true))
	}
	for key, value := range opts.Metadata {
		options = append(options, osssdk.Meta(key, value))
	}

	if err := s.bucket.PutObject(key, body, options...); err != nil {
		return normalizeOSSError(err)
	}
	return nil
}

func (s *OSSStore) Delete(ctx context.Context, key string) error {
	if err := s.bucket.DeleteObject(key, osssdk.WithContext(ctx)); err != nil {
		return normalizeOSSError(err)
	}
	return nil
}

func (s *OSSStore) Exists(ctx context.Context, key string) (bool, error) {
	exists, err := s.bucket.IsObjectExist(key, osssdk.WithContext(ctx))
	if err != nil {
		return false, normalizeOSSError(err)
	}
	return exists, nil
}

func (s *OSSStore) List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error) {
	options := []osssdk.Option{
		osssdk.WithContext(ctx),
		osssdk.Prefix(prefix),
	}
	if opts.Limit > 0 {
		options = append(options, osssdk.MaxKeys(opts.Limit))
	}
	if opts.Continuation != "" {
		options = append(options, osssdk.ContinuationToken(opts.Continuation))
	}

	result, err := s.bucket.ListObjectsV2(options...)
	if err != nil {
		return ListPage{}, normalizeOSSError(err)
	}

	objects := make([]ObjectInfo, 0, len(result.Objects))
	for _, object := range result.Objects {
		objects = append(objects, ObjectInfo{
			Key:          object.Key,
			Size:         object.Size,
			ETag:         strings.Trim(object.ETag, `"`),
			LastModified: object.LastModified,
		})
	}

	return ListPage{
		Objects:          objects,
		NextContinuation: result.NextContinuationToken,
	}, nil
}

func (s *OSSStore) SignedGetURL(_ context.Context, key string, expiry time.Duration) (string, error) {
	if expiry <= 0 {
		expiry = 15 * time.Minute
	}
	return s.bucket.SignURL(key, http.MethodGet, int64(expiry/time.Second))
}

func normalizeOSSError(err error) error {
	if err == nil {
		return nil
	}

	var serviceErr osssdk.ServiceError
	if ok := asServiceError(err, &serviceErr); ok {
		switch {
		case serviceErr.StatusCode == http.StatusNotFound:
			return fmt.Errorf("%w: %s", ErrNotFound, serviceErr.Code)
		case serviceErr.StatusCode == http.StatusConflict:
			return fmt.Errorf("%w: %s", ErrAlreadyExists, serviceErr.Code)
		}
	}

	return err
}

func asServiceError(err error, target *osssdk.ServiceError) bool {
	serviceErr, ok := err.(osssdk.ServiceError)
	if !ok {
		return false
	}
	*target = serviceErr
	return true
}

func firstHeader(headers http.Header, keys ...string) string {
	for _, key := range keys {
		if value := headers.Get(key); value != "" {
			return value
		}
	}
	return ""
}

func parseHTTPTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	t, err := time.Parse(http.TimeFormat, value)
	if err != nil {
		return time.Time{}
	}
	return t
}
