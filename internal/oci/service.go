package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	digest "github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cloudcarver/ossir/internal/store"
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

	var uploaded, skipped int
	for _, descriptor := range blobs {
		key := s.paths.Blob(descriptor.Digest)
		data, err := layout.ReadBlob(descriptor.Digest)
		if err != nil {
			return nil, fmt.Errorf("read local blob %s: %w", descriptor.Digest, err)
		}

		err = store.PutBytes(ctx, s.blobs, key, data, store.PutOptions{
			ContentType: descriptor.MediaType,
			NoOverwrite: true,
		})
		switch {
		case err == nil:
			uploaded++
		case store.IsAlreadyExists(err):
			if err := s.verifyRemoteBlob(ctx, descriptor); err != nil {
				return nil, err
			}
			skipped++
		default:
			return nil, fmt.Errorf("upload blob %s: %w", descriptor.Digest, err)
		}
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
