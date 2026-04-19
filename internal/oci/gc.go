package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	digest "github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cloudcarver/ossir/internal/store"
)

type SweepOptions struct {
	GracePeriod time.Duration
	DryRun      bool
}

type SweepResult struct {
	ScannedCurrents    int
	ScannedRevisions   int
	ScannedBlobs       int
	ReachableBlobs     int
	ReachableRevisions int
	DeletedRevisions   int
	ProtectedRevisions int
	DeletedBlobs       int
	ProtectedBlobs     int
	DeletedKeys        []string
	ProtectedKeys      []string
}

func (s *Service) SweepOrphanBlobs(ctx context.Context, opts SweepOptions) (*SweepResult, error) {
	reachable := make(map[digest.Digest]struct{})
	reachableRevisions := make(map[string]struct{})
	currents, err := listAllObjects(ctx, s.meta, s.paths.RepoPrefix)
	if err != nil {
		return nil, fmt.Errorf("list metadata objects: %w", err)
	}

	result := &SweepResult{}
	for _, object := range currents {
		if !strings.HasSuffix(object.Key, "/current.json") {
			continue
		}

		current, err := readJSON[TagCurrent](ctx, s.meta, object.Key)
		if err != nil {
			return nil, fmt.Errorf("read current ref %s: %w", object.Key, err)
		}

		revisionKey := strings.TrimSuffix(object.Key, "/current.json") + "/revisions/" + current.Revision + ".json"
		revision, err := readJSON[TagRevision](ctx, s.meta, revisionKey)
		if err != nil {
			return nil, fmt.Errorf("read revision %s: %w", revisionKey, err)
		}

		result.ScannedCurrents++
		reachableRevisions[revisionKey] = struct{}{}
		if err := s.markReachable(ctx, revision.Target, reachable); err != nil {
			return nil, err
		}
	}
	result.ReachableBlobs = len(reachable)
	result.ReachableRevisions = len(reachableRevisions)

	cutoff := time.Now().UTC().Add(-opts.GracePeriod)
	for _, object := range currents {
		_, _, _, ok := s.paths.ParseTagRevisionKey(object.Key)
		if !ok {
			continue
		}
		result.ScannedRevisions++
		if _, ok := reachableRevisions[object.Key]; ok {
			continue
		}
		if object.LastModified.IsZero() || object.LastModified.After(cutoff) {
			result.ProtectedRevisions++
			result.ProtectedKeys = append(result.ProtectedKeys, object.Key)
			continue
		}
		if opts.DryRun {
			result.DeletedRevisions++
			result.DeletedKeys = append(result.DeletedKeys, object.Key)
			continue
		}
		if err := s.meta.Delete(ctx, object.Key); err != nil && !store.IsNotFound(err) {
			return nil, fmt.Errorf("delete orphan revision %s: %w", object.Key, err)
		}
		result.DeletedRevisions++
		result.DeletedKeys = append(result.DeletedKeys, object.Key)
	}

	blobs, err := listAllObjects(ctx, s.blobs, s.paths.BlobPrefix)
	if err != nil {
		return nil, fmt.Errorf("list blob objects: %w", err)
	}
	result.ScannedBlobs = len(blobs)

	for _, object := range blobs {
		dgst, ok := s.paths.ParseBlobKey(object.Key)
		if !ok {
			continue
		}
		if _, ok := reachable[dgst]; ok {
			continue
		}
		if object.LastModified.IsZero() || object.LastModified.After(cutoff) {
			result.ProtectedBlobs++
			result.ProtectedKeys = append(result.ProtectedKeys, object.Key)
			continue
		}
		if opts.DryRun {
			result.DeletedBlobs++
			result.DeletedKeys = append(result.DeletedKeys, object.Key)
			continue
		}
		if err := s.blobs.Delete(ctx, object.Key); err != nil {
			return nil, fmt.Errorf("delete orphan blob %s: %w", object.Key, err)
		}
		result.DeletedBlobs++
		result.DeletedKeys = append(result.DeletedKeys, object.Key)
	}

	return result, nil
}

func (s *Service) markReachable(ctx context.Context, descriptor ociv1.Descriptor, reachable map[digest.Digest]struct{}) error {
	if descriptor.Digest == "" {
		return fmt.Errorf("descriptor digest is required")
	}
	if err := descriptor.Digest.Validate(); err != nil {
		return fmt.Errorf("invalid reachable digest %q: %w", descriptor.Digest, err)
	}
	if _, ok := reachable[descriptor.Digest]; ok {
		return nil
	}
	reachable[descriptor.Digest] = struct{}{}

	data, _, err := store.ReadAll(ctx, s.blobs, s.paths.Blob(descriptor.Digest))
	if err != nil {
		return fmt.Errorf("read reachable blob %s: %w", descriptor.Digest, err)
	}

	mediaType := descriptor.MediaType
	if mediaType == "" {
		mediaType, err = inferManifestMediaType(data)
		if err != nil {
			return nil
		}
	}

	switch {
	case isIndexMediaType(mediaType):
		var index ociv1.Index
		if err := json.Unmarshal(data, &index); err != nil {
			return fmt.Errorf("decode index %s: %w", descriptor.Digest, err)
		}
		for _, child := range index.Manifests {
			if err := s.markReachable(ctx, child, reachable); err != nil {
				return err
			}
		}
	case isManifestMediaType(mediaType):
		var manifest ociv1.Manifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return fmt.Errorf("decode manifest %s: %w", descriptor.Digest, err)
		}
		if manifest.Config.Digest != "" {
			if err := s.markReachable(ctx, manifest.Config, reachable); err != nil {
				return err
			}
		}
		for _, layer := range manifest.Layers {
			if err := s.markReachable(ctx, layer, reachable); err != nil {
				return err
			}
		}
	}

	return nil
}

func listAllObjects(ctx context.Context, st store.ObjectStore, prefix string) ([]store.ObjectInfo, error) {
	var (
		out          []store.ObjectInfo
		continuation string
	)

	for {
		page, err := st.List(ctx, prefix, store.ListOptions{
			Limit:        1000,
			Continuation: continuation,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page.Objects...)
		if page.NextContinuation == "" {
			return out, nil
		}
		continuation = page.NextContinuation
	}
}
