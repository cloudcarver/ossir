package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	digest "github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cloudcarver/ossir/internal/store"
)

var (
	publishRetryInitialDelay = time.Second
	publishRetryMaxDelay     = 15 * time.Second
	publishRetryMultiplier   = 1.5
)

type Service struct {
	blobs      store.ObjectStore
	meta       store.ObjectStore
	paths      Paths
	blobURLTTL time.Duration
}

func NewService(blobs, meta store.ObjectStore, paths Paths, blobURLTTL time.Duration) *Service {
	if paths.BlobPrefix == "" && paths.RepoPrefix == "" {
		paths = DefaultPaths()
	}
	if paths.BlobPrefix == "" {
		paths.BlobPrefix = DefaultPaths().BlobPrefix
	}
	if paths.RepoPrefix == "" {
		paths.RepoPrefix = DefaultPaths().RepoPrefix
	}
	if blobURLTTL <= 0 {
		blobURLTTL = 15 * time.Minute
	}
	return &Service{
		blobs:      blobs,
		meta:       meta,
		paths:      paths,
		blobURLTTL: blobURLTTL,
	}
}

func (s *Service) PublishLayout(ctx context.Context, params PublishParams) (*PublishResult, error) {
	if err := ValidateRepository(params.Repository); err != nil {
		return nil, err
	}
	if err := ValidateTag(params.Tag); err != nil {
		return nil, err
	}

	layout, err := OpenLayout(params.LayoutPath)
	if err != nil {
		return nil, err
	}

	target, err := layout.SelectDescriptor(params.SourceRef, params.Tag, params.SourceDigest)
	if err != nil {
		return nil, err
	}

	blobs, err := layout.Collect(target)
	if err != nil {
		return nil, err
	}
	if len(blobs) == 0 {
		return nil, fmt.Errorf("no blobs selected from layout")
	}
	target = blobs[0]

	uploaded, skipped, err := s.uploadBlobs(ctx, layout, blobs, params)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	revisionID := fmt.Sprintf("%s-%s", now.Format("20060102T150405.000000000Z"), target.Digest.Encoded()[:12])
	revision := TagRevision{
		SchemaVersion: 1,
		Repository:    params.Repository,
		Tag:           params.Tag,
		Revision:      revisionID,
		CreatedAt:     now,
		PublishedBy:   params.PublishedBy,
		Target:        target,
	}
	if err := s.writeJSON(ctx, s.meta, s.paths.TagRevision(params.Repository, params.Tag, revisionID), revision, true); err != nil {
		return nil, fmt.Errorf("write tag revision: %w", err)
	}

	current := TagCurrent{
		SchemaVersion: 1,
		Revision:      revisionID,
		UpdatedAt:     now,
	}
	if err := s.writeJSON(ctx, s.meta, s.paths.TagCurrent(params.Repository, params.Tag), current, false); err != nil {
		return nil, fmt.Errorf("write tag current pointer: %w", err)
	}

	result := &PublishResult{
		Repository:    params.Repository,
		Tag:           params.Tag,
		Revision:      revisionID,
		Target:        target,
		UploadedBlobs: uploaded,
		SkippedBlobs:  skipped,
	}
	if err := s.invalidateTagsIndex(ctx, params.Repository); err != nil {
		result.Warning = fmt.Sprintf("tag published but tags-index invalidation failed: %v", err)
	}

	return result, nil
}

type blobUploadJob struct {
	index      int
	total      int
	descriptor ociv1.Descriptor
}

func (s *Service) uploadBlobs(ctx context.Context, layout *LocalLayout, blobs []ociv1.Descriptor, params PublishParams) (int, int, error) {
	concurrency := publishConcurrency(params.UploadConcurrency, len(blobs))
	if concurrency == 0 {
		return 0, 0, nil
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan blobUploadJob)
	var wg sync.WaitGroup
	var countsMu sync.Mutex
	var errMu sync.Mutex
	var firstErr error
	var uploaded, skipped int

	setErr := func(err error) {
		errMu.Lock()
		defer errMu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	getErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return firstErr
	}
	report := func(job blobUploadJob, status PublishProgressStatus, bytesCompleted int64, retryAttempt int, retryDelay time.Duration, eventErr error) {
		if params.Progress == nil {
			return
		}
		countsMu.Lock()
		u, sk := uploaded, skipped
		completed := u + sk
		countsMu.Unlock()
		event := PublishProgressEvent{
			Status:         status,
			Descriptor:     job.descriptor,
			Index:          job.index,
			Total:          job.total,
			Completed:      completed,
			Uploaded:       u,
			Skipped:        sk,
			BytesCompleted: bytesCompleted,
			BytesTotal:     job.descriptor.Size,
			RetryAttempt:   retryAttempt,
			RetryDelay:     retryDelay,
		}
		if eventErr != nil {
			event.Error = eventErr.Error()
		}
		params.Progress(event)
	}

	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if ctx.Err() != nil {
					return
				}

				status, err := s.uploadBlob(ctx, layout, job, report)
				if err != nil {
					setErr(err)
					return
				}

				countsMu.Lock()
				switch status {
				case PublishProgressUploaded:
					uploaded++
				case PublishProgressSkipped:
					skipped++
				}
				countsMu.Unlock()
				report(job, status, job.descriptor.Size, 0, 0, nil)
			}
		}()
	}

send:
	for i, descriptor := range blobs {
		job := blobUploadJob{
			index:      i + 1,
			total:      len(blobs),
			descriptor: descriptor,
		}
		select {
		case jobs <- job:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()

	if err := getErr(); err != nil {
		return uploaded, skipped, err
	}
	if err := ctx.Err(); err != nil {
		return uploaded, skipped, err
	}
	return uploaded, skipped, nil
}

func publishConcurrency(requested, total int) int {
	if total <= 0 {
		return 0
	}
	concurrency := requested
	if concurrency <= 0 {
		concurrency = runtime.NumCPU() * 2
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > total {
		concurrency = total
	}
	return concurrency
}

func (s *Service) uploadBlob(ctx context.Context, layout *LocalLayout, job blobUploadJob, report func(blobUploadJob, PublishProgressStatus, int64, int, time.Duration, error)) (PublishProgressStatus, error) {
	descriptor := job.descriptor
	key := s.paths.Blob(descriptor.Digest)

	delay := publishRetryInitialDelay
	if delay <= 0 {
		delay = time.Second
	}
	maxDelay := publishRetryMaxDelay
	if maxDelay <= 0 {
		maxDelay = 15 * time.Second
	}

	for attempt := 0; ; attempt++ {
		status, err := s.uploadBlobOnce(ctx, layout, job, key, report)
		if err == nil {
			return status, nil
		}
		if !isRetryableObjectStoreError(ctx, err) {
			return "", fmt.Errorf("upload blob %s: %w", descriptor.Digest, err)
		}

		retryAttempt := attempt + 1
		report(job, PublishProgressRetrying, 0, retryAttempt, delay, err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}

		delay = nextPublishRetryDelay(delay, maxDelay)
	}
}

func nextPublishRetryDelay(current, maxDelay time.Duration) time.Duration {
	next := time.Duration(float64(current) * publishRetryMultiplier)
	if next <= current {
		next = current + time.Second
	}
	if next > maxDelay {
		return maxDelay
	}
	return next
}

func (s *Service) uploadBlobOnce(ctx context.Context, layout *LocalLayout, job blobUploadJob, key string, report func(blobUploadJob, PublishProgressStatus, int64, int, time.Duration, error)) (PublishProgressStatus, error) {
	descriptor := job.descriptor
	file, err := os.Open(layout.BlobPath(descriptor.Digest))
	if err != nil {
		return "", fmt.Errorf("open local blob %s: %w", descriptor.Digest, err)
	}
	defer file.Close()

	report(job, PublishProgressUploading, 0, 0, 0, nil)
	reader := &progressReader{
		reader: file,
		total:  descriptor.Size,
		report: func(bytesCompleted int64) {
			report(job, PublishProgressUploading, bytesCompleted, 0, 0, nil)
		},
	}

	err = s.blobs.Put(ctx, key, reader, descriptor.Size, store.PutOptions{
		ContentType: descriptor.MediaType,
		NoOverwrite: true,
	})
	switch {
	case err == nil:
		return PublishProgressUploaded, nil
	case store.IsAlreadyExists(err):
		if err := s.verifyRemoteBlob(ctx, descriptor); err != nil {
			return "", err
		}
		return PublishProgressSkipped, nil
	default:
		return "", err
	}
}

func isRetryableObjectStoreError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, pattern := range []string{
		"server closed idle connection",
		"connection reset",
		"connection refused",
		"connection aborted",
		"broken pipe",
		"timeout",
		"temporarily unavailable",
		"temporary",
	} {
		if strings.Contains(message, pattern) {
			return true
		}
	}
	return false
}

type progressReader struct {
	reader       io.ReadSeeker
	total        int64
	completed    int64
	lastReported int64
	report       func(int64)
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.completed += int64(n)
		if r.completed == r.total || r.completed-r.lastReported >= 1024*1024 {
			r.lastReported = r.completed
			r.report(r.completed)
		}
	}
	return n, err
}

func (r *progressReader) Seek(offset int64, whence int) (int64, error) {
	position, err := r.reader.Seek(offset, whence)
	if err != nil {
		return position, err
	}
	r.completed = position
	r.lastReported = position
	return position, nil
}

var _ io.ReadSeeker = (*progressReader)(nil)

func (s *Service) ReadManifest(ctx context.Context, repository, reference string) ([]byte, ociv1.Descriptor, error) {
	if err := ValidateRepository(repository); err != nil {
		return nil, ociv1.Descriptor{}, err
	}

	if dgst, err := parseDigestReference(reference); err == nil {
		data, _, err := store.ReadAll(ctx, s.blobs, s.paths.Blob(dgst))
		if err != nil {
			return nil, ociv1.Descriptor{}, err
		}
		mediaType, err := inferManifestMediaType(data)
		if err != nil {
			return nil, ociv1.Descriptor{}, fmt.Errorf("digest %s is not a manifest or index", dgst)
		}
		return data, ociv1.Descriptor{
			MediaType: mediaType,
			Digest:    dgst,
			Size:      int64(len(data)),
		}, nil
	}

	revision, err := s.resolveTag(ctx, repository, reference)
	if err != nil {
		return nil, ociv1.Descriptor{}, err
	}
	data, _, err := store.ReadAll(ctx, s.blobs, s.paths.Blob(revision.Target.Digest))
	if err != nil {
		return nil, ociv1.Descriptor{}, err
	}
	return data, revision.Target, nil
}

func (s *Service) HeadBlob(ctx context.Context, dgst digest.Digest) (store.ObjectInfo, error) {
	return s.blobs.Head(ctx, s.paths.Blob(dgst))
}

func (s *Service) BlobRedirectURL(ctx context.Context, dgst digest.Digest) (string, error) {
	return s.blobs.SignedGetURL(ctx, s.paths.Blob(dgst), s.blobURLTTL)
}

func (s *Service) resolveTag(ctx context.Context, repository, tag string) (TagRevision, error) {
	if err := ValidateTag(tag); err != nil {
		return TagRevision{}, err
	}

	current, err := readJSON[TagCurrent](ctx, s.meta, s.paths.TagCurrent(repository, tag))
	if err != nil {
		return TagRevision{}, err
	}
	return readJSON[TagRevision](ctx, s.meta, s.paths.TagRevision(repository, tag, current.Revision))
}

func (s *Service) DeleteTag(ctx context.Context, repository, tag string) (*DeleteTagResult, error) {
	if err := ValidateRepository(repository); err != nil {
		return nil, err
	}
	if err := ValidateTag(tag); err != nil {
		return nil, err
	}

	result := &DeleteTagResult{
		Repository: repository,
		Tag:        tag,
	}
	currentKey := s.paths.TagCurrent(repository, tag)
	exists, err := s.meta.Exists(ctx, currentKey)
	if err != nil {
		return nil, fmt.Errorf("check tag current ref: %w", err)
	}
	if !exists {
		if err := s.invalidateTagsIndex(ctx, repository); err != nil {
			result.Warning = fmt.Sprintf("tag already absent but tags-index invalidation failed: %v", err)
		}
		return result, nil
	}

	err = s.meta.Delete(ctx, currentKey)
	switch {
	case err == nil:
		result.Deleted = true
	case store.IsNotFound(err):
	default:
		return nil, fmt.Errorf("delete tag current ref: %w", err)
	}

	if err := s.invalidateTagsIndex(ctx, repository); err != nil {
		result.Warning = fmt.Sprintf("tag deleted but tags-index invalidation failed: %v", err)
	}
	return result, nil
}

func (s *Service) DeleteRepository(ctx context.Context, repository string) (*DeleteRepositoryResult, error) {
	if err := ValidateRepository(repository); err != nil {
		return nil, err
	}

	objects, err := listAllObjects(ctx, s.meta, s.paths.TagCurrentPrefix(repository))
	if err != nil {
		return nil, fmt.Errorf("list repository tag refs: %w", err)
	}

	result := &DeleteRepositoryResult{Repository: repository}
	for _, object := range objects {
		repo, _, ok := s.paths.ParseTagCurrentKey(object.Key)
		if !ok || repo != repository {
			continue
		}
		if err := s.meta.Delete(ctx, object.Key); err != nil && !store.IsNotFound(err) {
			return nil, fmt.Errorf("delete tag ref %s: %w", object.Key, err)
		}
		result.DeletedTags++
	}

	if err := s.invalidateTagsIndex(ctx, repository); err != nil {
		result.Warning = fmt.Sprintf("repository deleted but tags-index invalidation failed: %v", err)
	}
	return result, nil
}

func (s *Service) RebuildTagsIndex(ctx context.Context, repository string) (*RebuildTagsIndexResult, error) {
	if err := ValidateRepository(repository); err != nil {
		return nil, err
	}

	objects, err := listAllObjects(ctx, s.meta, s.paths.TagCurrentPrefix(repository))
	if err != nil {
		return nil, fmt.Errorf("list repository tag refs: %w", err)
	}

	seen := make(map[string]struct{})
	tags := make([]string, 0, len(objects))
	for _, object := range objects {
		repo, tag, ok := s.paths.ParseTagCurrentKey(object.Key)
		if !ok || repo != repository {
			continue
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		tags = append(tags, tag)
	}
	sort.Strings(tags)

	if len(tags) == 0 {
		if err := s.meta.Delete(ctx, s.paths.TagsIndex(repository)); err != nil && !store.IsNotFound(err) {
			return nil, fmt.Errorf("delete empty tags-index: %w", err)
		}
		return &RebuildTagsIndexResult{
			Repository: repository,
			Tags:       nil,
		}, nil
	}

	index := TagsIndex{
		SchemaVersion: 1,
		Tags:          tags,
		UpdatedAt:     time.Now().UTC(),
	}
	if err := s.writeJSON(ctx, s.meta, s.paths.TagsIndex(repository), index, false); err != nil {
		return nil, fmt.Errorf("write tags-index: %w", err)
	}
	return &RebuildTagsIndexResult{
		Repository: repository,
		Tags:       tags,
	}, nil
}

func (s *Service) verifyRemoteBlob(ctx context.Context, descriptor ociv1.Descriptor) error {
	info, err := s.blobs.Head(ctx, s.paths.Blob(descriptor.Digest))
	if err != nil {
		return fmt.Errorf("head existing blob %s: %w", descriptor.Digest, err)
	}
	if descriptor.Size != 0 && info.Size != descriptor.Size {
		return fmt.Errorf("remote blob %s exists with size %d, expected %d", descriptor.Digest, info.Size, descriptor.Size)
	}
	return nil
}

func (s *Service) invalidateTagsIndex(ctx context.Context, repository string) error {
	err := s.meta.Delete(ctx, s.paths.TagsIndex(repository))
	if store.IsNotFound(err) {
		return nil
	}
	return err
}

func (s *Service) writeJSON(ctx context.Context, target store.ObjectStore, key string, value any, noOverwrite bool) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return store.PutBytes(ctx, target, key, payload, store.PutOptions{
		ContentType: "application/json",
		NoOverwrite: noOverwrite,
	})
}

func readJSON[T any](ctx context.Context, st store.ObjectStore, key string) (T, error) {
	var zero T
	data, _, err := store.ReadAll(ctx, st, key)
	if err != nil {
		return zero, err
	}

	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return zero, err
	}
	return value, nil
}

func parseDigestReference(reference string) (digest.Digest, error) {
	dgst := digest.Digest(reference)
	if err := dgst.Validate(); err != nil {
		return "", err
	}
	return dgst, nil
}
