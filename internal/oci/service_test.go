package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cloudcarver/ossir/internal/store"
)

type flakyPutStore struct {
	store.ObjectStore
	mu       sync.Mutex
	failures int
}

func (s *flakyPutStore) Put(ctx context.Context, key string, body io.Reader, size int64, opts store.PutOptions) error {
	s.mu.Lock()
	if s.failures > 0 {
		s.failures--
		s.mu.Unlock()
		return fmt.Errorf("server closed idle connection")
	}
	s.mu.Unlock()
	return s.ObjectStore.Put(ctx, key, body, size, opts)
}

func TestPublishLayoutAndReadManifest(t *testing.T) {
	t.Parallel()

	layout := createTestLayout(t)
	blobStore := store.NewMemoryStore("https://blobs.example.test")
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := NewService(blobStore, metaStore, DefaultPaths(), 5*time.Minute)

	result, err := service.PublishLayout(context.Background(), PublishParams{
		LayoutPath:  layout.root,
		Repository:  "example/app",
		Tag:         "latest",
		PublishedBy: "test",
	})
	if err != nil {
		t.Fatalf("PublishLayout() error = %v", err)
	}

	if result.UploadedBlobs != 7 {
		t.Fatalf("UploadedBlobs = %d, want 7", result.UploadedBlobs)
	}
	if result.SkippedBlobs != 0 {
		t.Fatalf("SkippedBlobs = %d, want 0", result.SkippedBlobs)
	}
	if result.Warning != "" {
		t.Fatalf("Warning = %q, want empty", result.Warning)
	}
	if result.Target.Digest != layout.indexDescriptor.Digest {
		t.Fatalf("target digest = %s, want %s", result.Target.Digest, layout.indexDescriptor.Digest)
	}

	tagsIndexExists, err := metaStore.Exists(context.Background(), service.paths.TagsIndex("example/app"))
	if err != nil {
		t.Fatalf("Exists(tags-index) error = %v", err)
	}
	if tagsIndexExists {
		t.Fatalf("tags-index exists after publish, want invalidated")
	}

	data, descriptor, err := service.ReadManifest(context.Background(), "example/app", "latest")
	if err != nil {
		t.Fatalf("ReadManifest(tag) error = %v", err)
	}
	if descriptor.MediaType != ociv1.MediaTypeImageIndex {
		t.Fatalf("manifest mediaType = %s, want %s", descriptor.MediaType, ociv1.MediaTypeImageIndex)
	}
	if descriptor.Digest != layout.indexDescriptor.Digest {
		t.Fatalf("manifest digest = %s, want %s", descriptor.Digest, layout.indexDescriptor.Digest)
	}
	if string(data) != string(layout.indexBytes) {
		t.Fatalf("manifest bytes mismatch")
	}

	second, err := service.PublishLayout(context.Background(), PublishParams{
		LayoutPath: layout.root,
		Repository: "example/app",
		Tag:        "latest",
	})
	if err != nil {
		t.Fatalf("second PublishLayout() error = %v", err)
	}
	if second.UploadedBlobs != 0 {
		t.Fatalf("second UploadedBlobs = %d, want 0", second.UploadedBlobs)
	}
	if second.SkippedBlobs != 7 {
		t.Fatalf("second SkippedBlobs = %d, want 7", second.SkippedBlobs)
	}

	info, err := service.HeadBlob(context.Background(), layout.layers[0].Digest)
	if err != nil {
		t.Fatalf("HeadBlob() error = %v", err)
	}
	if info.Size != layout.layers[0].Size {
		t.Fatalf("blob size = %d, want %d", info.Size, layout.layers[0].Size)
	}
}

func TestPublishLayoutReportsParallelUploadProgress(t *testing.T) {
	t.Parallel()

	layout := createTestLayout(t)
	blobStore := store.NewMemoryStore("https://blobs.example.test")
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := NewService(blobStore, metaStore, DefaultPaths(), 5*time.Minute)

	var (
		mu     sync.Mutex
		events []PublishProgressEvent
	)
	progress := func(event PublishProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}

	result, err := service.PublishLayout(context.Background(), PublishParams{
		LayoutPath:        layout.root,
		Repository:        "example/app",
		Tag:               "latest",
		UploadConcurrency: 3,
		Progress:          progress,
	})
	if err != nil {
		t.Fatalf("PublishLayout() error = %v", err)
	}
	if result.UploadedBlobs != 7 {
		t.Fatalf("UploadedBlobs = %d, want 7", result.UploadedBlobs)
	}

	uploaded := countProgress(events, PublishProgressUploaded)
	uploading := countProgress(events, PublishProgressUploading)
	if uploaded != 7 {
		t.Fatalf("uploaded progress events = %d, want 7", uploaded)
	}
	if uploading == 0 {
		t.Fatalf("uploading progress events = 0, want > 0")
	}
	for _, event := range events {
		if event.Total != 7 {
			t.Fatalf("event.Total = %d, want 7", event.Total)
		}
	}

	events = nil
	second, err := service.PublishLayout(context.Background(), PublishParams{
		LayoutPath:        layout.root,
		Repository:        "example/app",
		Tag:               "latest",
		UploadConcurrency: 3,
		Progress:          progress,
	})
	if err != nil {
		t.Fatalf("second PublishLayout() error = %v", err)
	}
	if second.SkippedBlobs != 7 {
		t.Fatalf("second SkippedBlobs = %d, want 7", second.SkippedBlobs)
	}
	if skipped := countProgress(events, PublishProgressSkipped); skipped != 7 {
		t.Fatalf("skipped progress events = %d, want 7", skipped)
	}
}

func TestPublishLayoutRetriesTransientUploadFailure(t *testing.T) {
	layout := createTestLayout(t)
	blobStore := &flakyPutStore{
		ObjectStore: store.NewMemoryStore("https://blobs.example.test"),
		failures:    1,
	}
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := NewService(blobStore, metaStore, DefaultPaths(), 5*time.Minute)

	var (
		mu     sync.Mutex
		events []PublishProgressEvent
	)
	progress := func(event PublishProgressEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}

	result, err := service.PublishLayout(context.Background(), PublishParams{
		LayoutPath:        layout.root,
		Repository:        "example/app",
		Tag:               "latest",
		UploadConcurrency: 1,
		Progress:          progress,
	})
	if err != nil {
		t.Fatalf("PublishLayout() error = %v", err)
	}
	if result.UploadedBlobs != 7 {
		t.Fatalf("UploadedBlobs = %d, want 7", result.UploadedBlobs)
	}

	var retry PublishProgressEvent
	for _, event := range events {
		if event.Status == PublishProgressRetrying {
			retry = event
			break
		}
	}
	if retry.RetryAttempt != 1 {
		t.Fatalf("RetryAttempt = %d, want 1", retry.RetryAttempt)
	}
	if retry.RetryDelay != time.Second {
		t.Fatalf("RetryDelay = %s, want %s", retry.RetryDelay, time.Second)
	}
	if retry.Error == "" {
		t.Fatalf("retry Error is empty")
	}
}

func TestPublishConcurrencyDefaultUsesAllBlobsUpToTwiceCPU(t *testing.T) {
	t.Parallel()

	maxDefault := runtime.NumCPU() * 2
	if got := publishConcurrency(0, maxDefault+3); got != maxDefault {
		t.Fatalf("publishConcurrency(default, total > max) = %d, want %d", got, maxDefault)
	}
	if got := publishConcurrency(0, 3); got != 3 {
		t.Fatalf("publishConcurrency(default, 3) = %d, want 3", got)
	}
	if got := publishConcurrency(2, 10); got != 2 {
		t.Fatalf("publishConcurrency(2, 10) = %d, want 2", got)
	}
	if got := publishConcurrency(99, 3); got != 3 {
		t.Fatalf("publishConcurrency(99, 3) = %d, want 3", got)
	}
}

func TestNextPublishRetryDelay(t *testing.T) {
	t.Parallel()

	if got := nextPublishRetryDelay(time.Second, 15*time.Second); got != 1500*time.Millisecond {
		t.Fatalf("nextPublishRetryDelay(1s) = %s, want 1.5s", got)
	}
	if got := nextPublishRetryDelay(14*time.Second, 15*time.Second); got != 15*time.Second {
		t.Fatalf("nextPublishRetryDelay(14s) = %s, want 15s", got)
	}
}

func TestRebuildTagsIndexAfterPublishAndDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	layout := createTestLayout(t)
	blobStore := store.NewMemoryStore("https://blobs.example.test")
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := NewService(blobStore, metaStore, DefaultPaths(), 5*time.Minute)

	for _, publish := range []PublishParams{
		{LayoutPath: layout.root, Repository: "example/app", Tag: "latest"},
		{LayoutPath: layout.root, Repository: "example/app", Tag: "stable"},
	} {
		if _, err := service.PublishLayout(ctx, publish); err != nil {
			t.Fatalf("PublishLayout(%s:%s) error = %v", publish.Repository, publish.Tag, err)
		}
	}

	result, err := service.RebuildTagsIndex(ctx, "example/app")
	if err != nil {
		t.Fatalf("RebuildTagsIndex() error = %v", err)
	}
	if !slices.Equal(result.Tags, []string{"latest", "stable"}) {
		t.Fatalf("RebuildTagsIndex tags = %v, want [latest stable]", result.Tags)
	}

	index, err := readJSON[TagsIndex](ctx, metaStore, service.paths.TagsIndex("example/app"))
	if err != nil {
		t.Fatalf("readJSON(tags-index) error = %v", err)
	}
	if !slices.Equal(index.Tags, []string{"latest", "stable"}) {
		t.Fatalf("stored tags-index = %v, want [latest stable]", index.Tags)
	}

	deleted, err := service.DeleteTag(ctx, "example/app", "latest")
	if err != nil {
		t.Fatalf("DeleteTag() error = %v", err)
	}
	if !deleted.Deleted {
		t.Fatalf("DeleteTag().Deleted = false, want true")
	}

	if _, _, err := service.ReadManifest(ctx, "example/app", "latest"); !store.IsNotFound(err) {
		t.Fatalf("ReadManifest(latest) error = %v, want not found", err)
	}

	exists, err := metaStore.Exists(ctx, service.paths.TagsIndex("example/app"))
	if err != nil {
		t.Fatalf("Exists(tags-index after delete) error = %v", err)
	}
	if exists {
		t.Fatalf("tags-index exists after delete, want invalidated")
	}

	result, err = service.RebuildTagsIndex(ctx, "example/app")
	if err != nil {
		t.Fatalf("RebuildTagsIndex(after delete) error = %v", err)
	}
	if !slices.Equal(result.Tags, []string{"stable"}) {
		t.Fatalf("RebuildTagsIndex(after delete) tags = %v, want [stable]", result.Tags)
	}

	deleted, err = service.DeleteTag(ctx, "example/app", "latest")
	if err != nil {
		t.Fatalf("DeleteTag(idempotent) error = %v", err)
	}
	if deleted.Deleted {
		t.Fatalf("DeleteTag(idempotent).Deleted = true, want false")
	}
}

func TestDeleteRepositoryRemovesCurrentsForSingleRepository(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	layout := createTestLayout(t)
	blobStore := store.NewMemoryStore("https://blobs.example.test")
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := NewService(blobStore, metaStore, DefaultPaths(), 5*time.Minute)

	for _, publish := range []PublishParams{
		{LayoutPath: layout.root, Repository: "example/app", Tag: "latest"},
		{LayoutPath: layout.root, Repository: "example/app", Tag: "stable"},
		{LayoutPath: layout.root, Repository: "other/app", Tag: "latest"},
	} {
		if _, err := service.PublishLayout(ctx, publish); err != nil {
			t.Fatalf("PublishLayout(%s:%s) error = %v", publish.Repository, publish.Tag, err)
		}
	}

	result, err := service.DeleteRepository(ctx, "example/app")
	if err != nil {
		t.Fatalf("DeleteRepository() error = %v", err)
	}
	if result.DeletedTags != 2 {
		t.Fatalf("DeleteRepository().DeletedTags = %d, want 2", result.DeletedTags)
	}

	if _, _, err := service.ReadManifest(ctx, "example/app", "latest"); !store.IsNotFound(err) {
		t.Fatalf("ReadManifest(example/app:latest) error = %v, want not found", err)
	}
	if _, _, err := service.ReadManifest(ctx, "example/app", "stable"); !store.IsNotFound(err) {
		t.Fatalf("ReadManifest(example/app:stable) error = %v, want not found", err)
	}
	if _, _, err := service.ReadManifest(ctx, "other/app", "latest"); err != nil {
		t.Fatalf("ReadManifest(other/app:latest) error = %v", err)
	}
}

func TestSweepOrphanBlobsDeletesUnreachableRevisionsAndBlobs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	layout := createTestLayout(t)
	descriptors := collectLayoutDescriptors(t, layout.root)
	blobStore := store.NewMemoryStore("https://blobs.example.test")
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := NewService(blobStore, metaStore, DefaultPaths(), 5*time.Minute)

	published, err := service.PublishLayout(ctx, PublishParams{
		LayoutPath: layout.root,
		Repository: "example/app",
		Tag:        "latest",
	})
	if err != nil {
		t.Fatalf("PublishLayout() error = %v", err)
	}

	if _, err := service.DeleteTag(ctx, "example/app", "latest"); err != nil {
		t.Fatalf("DeleteTag() error = %v", err)
	}

	time.Sleep(20 * time.Millisecond)

	swept, err := service.SweepOrphanBlobs(ctx, SweepOptions{})
	if err != nil {
		t.Fatalf("SweepOrphanBlobs() error = %v", err)
	}
	if swept.ReachableBlobs != 0 {
		t.Fatalf("ReachableBlobs = %d, want 0", swept.ReachableBlobs)
	}
	if swept.DeletedRevisions != 1 {
		t.Fatalf("DeletedRevisions = %d, want 1", swept.DeletedRevisions)
	}
	if swept.DeletedBlobs != len(descriptors) {
		t.Fatalf("DeletedBlobs = %d, want %d", swept.DeletedBlobs, len(descriptors))
	}

	revisionKey := service.paths.TagRevision("example/app", "latest", published.Revision)
	revisionExists, err := metaStore.Exists(ctx, revisionKey)
	if err != nil {
		t.Fatalf("Exists(%s) error = %v", revisionKey, err)
	}
	if revisionExists {
		t.Fatalf("revision %s still exists after sweep", revisionKey)
	}

	for _, descriptor := range descriptors {
		exists, err := blobStore.Exists(ctx, service.paths.Blob(descriptor.Digest))
		if err != nil {
			t.Fatalf("Exists(blob %s) error = %v", descriptor.Digest, err)
		}
		if exists {
			t.Fatalf("blob %s still exists after sweep", descriptor.Digest)
		}
	}
}

type testLayout struct {
	root            string
	indexBytes      []byte
	indexDescriptor ociv1.Descriptor
	layers          []ociv1.Descriptor
}

func createTestLayout(t *testing.T) testLayout {
	t.Helper()

	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "blobs", "sha256"))
	writeJSONFile(t, filepath.Join(root, ociv1.ImageLayoutFile), map[string]string{
		"imageLayoutVersion": ociv1.ImageLayoutVersion,
	})

	layerA := writeBlob(t, root, ociv1.MediaTypeImageLayer, []byte("layer-a"))
	layerB := writeBlob(t, root, ociv1.MediaTypeImageLayer, []byte("layer-b"))
	configA := writeBlob(t, root, ociv1.MediaTypeImageConfig, mustJSON(t, map[string]any{
		"architecture": "amd64",
		"os":           "linux",
	}))
	configB := writeBlob(t, root, ociv1.MediaTypeImageConfig, mustJSON(t, map[string]any{
		"architecture": "arm64",
		"os":           "linux",
	}))

	manifestA := writeBlob(t, root, ociv1.MediaTypeImageManifest, mustJSON(t, ociv1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageManifest,
		Config:    configA,
		Layers:    []ociv1.Descriptor{layerA},
	}))
	manifestB := writeBlob(t, root, ociv1.MediaTypeImageManifest, mustJSON(t, ociv1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageManifest,
		Config:    configB,
		Layers:    []ociv1.Descriptor{layerB},
	}))

	indexBytes := mustJSON(t, ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageIndex,
		Manifests: []ociv1.Descriptor{
			withPlatform(manifestA, "linux", "amd64"),
			withPlatform(manifestB, "linux", "arm64"),
		},
	})
	indexDescriptor := writeBlob(t, root, ociv1.MediaTypeImageIndex, indexBytes)

	writeJSONFile(t, filepath.Join(root, ociv1.ImageIndexFile), ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []ociv1.Descriptor{
			annotateRef(indexDescriptor, "release"),
		},
	})

	return testLayout{
		root:            root,
		indexBytes:      indexBytes,
		indexDescriptor: indexDescriptor,
		layers:          []ociv1.Descriptor{layerA, layerB},
	}
}

func writeBlob(t *testing.T, root, mediaType string, data []byte) ociv1.Descriptor {
	t.Helper()
	dgst := digest.FromBytes(data)
	blobPath := filepath.Join(root, "blobs", dgst.Algorithm().String(), dgst.Encoded())
	mkdirAll(t, filepath.Dir(blobPath))
	if err := os.WriteFile(blobPath, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", blobPath, err)
	}
	return ociv1.Descriptor{
		MediaType: mediaType,
		Digest:    dgst,
		Size:      int64(len(data)),
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return data
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	data := mustJSON(t, value)
	mkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
}

func withPlatform(desc ociv1.Descriptor, osName, arch string) ociv1.Descriptor {
	desc.Platform = &ociv1.Platform{
		OS:           osName,
		Architecture: arch,
	}
	return desc
}

func annotateRef(desc ociv1.Descriptor, ref string) ociv1.Descriptor {
	desc.Annotations = map[string]string{
		ociv1.AnnotationRefName: ref,
	}
	return desc
}

func collectLayoutDescriptors(t *testing.T, root string) []ociv1.Descriptor {
	t.Helper()

	layout, err := OpenLayout(root)
	if err != nil {
		t.Fatalf("OpenLayout() error = %v", err)
	}
	target, err := layout.SelectDescriptor("", "latest", "")
	if err != nil {
		t.Fatalf("SelectDescriptor() error = %v", err)
	}
	descriptors, err := layout.Collect(target)
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	return descriptors
}

func countProgress(events []PublishProgressEvent, status PublishProgressStatus) int {
	count := 0
	for _, event := range events {
		if event.Status == status {
			count++
		}
	}
	return count
}
