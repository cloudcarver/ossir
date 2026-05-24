package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cloudcarver/ossir/internal/oci"
	"github.com/cloudcarver/ossir/internal/store"
)

func TestRegistryHandlerPullPaths(t *testing.T) {
	t.Parallel()

	layout := createRegistryTestLayout(t)
	blobStore := store.NewMemoryStore("https://blobs.example.test")
	metaStore := store.NewMemoryStore("https://meta.example.test")
	service := oci.NewService(blobStore, metaStore, oci.DefaultPaths(), 5*time.Minute)
	internalService := oci.NewService(signedURLStore{
		ObjectStore: blobStore,
		baseURL:     "https://internal-blobs.example.test",
	}, metaStore, oci.DefaultPaths(), 5*time.Minute)

	if _, err := service.PublishLayout(context.Background(), oci.PublishParams{
		LayoutPath: layout.root,
		Repository: "example/app",
		Tag:        "latest",
	}); err != nil {
		t.Fatalf("PublishLayout() error = %v", err)
	}

	handler := NewHandlerWithInternal(service, internalService)

	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v2/ status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/example/app/manifests/latest", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET manifest by tag status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Docker-Content-Digest"); got != layout.indexDescriptor.Digest.String() {
		t.Fatalf("Docker-Content-Digest = %s, want %s", got, layout.indexDescriptor.Digest)
	}
	if rec.Body.String() != string(layout.indexBytes) {
		t.Fatalf("manifest body mismatch")
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/example/app/manifests/"+layout.indexDescriptor.Digest.String(), nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET manifest by digest status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodHead, "/v2/example/app/blobs/"+layout.layer.Digest.String(), nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD blob status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Length"); got != "7" {
		t.Fatalf("HEAD blob Content-Length = %s, want 7", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/example/app/blobs/"+layout.layer.Digest.String(), nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("GET blob status = %d, want 307", rec.Code)
	}
	if got := rec.Header().Get("Location"); !strings.HasPrefix(got, "https://blobs.example.test/") {
		t.Fatalf("GET blob Location = %s, want public blob host", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Host = "internal.registry.example.test"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET internal host /v2/ status = %d, want 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v2/example/app/blobs/"+layout.layer.Digest.String(), nil)
	req.Host = "internal.registry.example.test"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("GET internal blob status = %d, want 307", rec.Code)
	}
	if got := rec.Header().Get("Location"); !strings.HasPrefix(got, "https://internal-blobs.example.test/") {
		t.Fatalf("GET internal blob Location = %s, want internal blob host", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/internal/v2/", nil)
	req.Host = "internal.registry.example.test"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /internal/v2/ status = %d, want 404", rec.Code)
	}
}

type registryTestLayout struct {
	root            string
	indexBytes      []byte
	indexDescriptor ociv1.Descriptor
	layer           ociv1.Descriptor
}

func createRegistryTestLayout(t *testing.T) registryTestLayout {
	t.Helper()

	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "blobs", "sha256"))
	writeJSONFile(t, filepath.Join(root, ociv1.ImageLayoutFile), map[string]string{
		"imageLayoutVersion": ociv1.ImageLayoutVersion,
	})

	layer := writeBlob(t, root, ociv1.MediaTypeImageLayer, []byte("payload"))
	config := writeBlob(t, root, ociv1.MediaTypeImageConfig, mustJSON(t, map[string]any{
		"architecture": "amd64",
		"os":           "linux",
	}))
	manifest := writeBlob(t, root, ociv1.MediaTypeImageManifest, mustJSON(t, ociv1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ociv1.Descriptor{layer},
	}))
	indexBytes := mustJSON(t, ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageIndex,
		Manifests: []ociv1.Descriptor{
			withPlatform(manifest, "linux", "amd64"),
		},
	})
	indexDescriptor := writeBlob(t, root, ociv1.MediaTypeImageIndex, indexBytes)
	writeJSONFile(t, filepath.Join(root, ociv1.ImageIndexFile), ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []ociv1.Descriptor{
			annotateRef(indexDescriptor, "release"),
		},
	})

	return registryTestLayout{
		root:            root,
		indexBytes:      indexBytes,
		indexDescriptor: indexDescriptor,
		layer:           layer,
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

type signedURLStore struct {
	store.ObjectStore
	baseURL string
}

func (s signedURLStore) SignedGetURL(_ context.Context, key string, expiry time.Duration) (string, error) {
	if expiry <= 0 {
		expiry = 15 * time.Minute
	}
	return fmt.Sprintf("%s/%s?expires=%d", strings.TrimRight(s.baseURL, "/"), url.PathEscape(key), time.Now().UTC().Add(expiry).Unix()), nil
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
