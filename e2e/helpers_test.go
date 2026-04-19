package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	osssdk "github.com/aliyun/aliyun-oss-go-sdk/oss"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cloudcarver/ossir/internal/oci"
	"github.com/cloudcarver/ossir/internal/registry"
	"github.com/cloudcarver/ossir/internal/store"
)

var (
	suiteOnce sync.Once
	suiteCfg  *suiteConfig
	suiteErr  error
)

type suiteConfig struct {
	accessKeyID     string
	accessKeySecret string
	securityToken   string
	region          string
	endpoint        string
	sharedBucket    string
}

type harness struct {
	ctx         context.Context
	client      *osssdk.Client
	bucket      string
	created     bool
	blobStore   store.ObjectStore
	metaStore   store.ObjectStore
	service     *oci.Service
	paths       oci.Paths
	server      *httptest.Server
	repository  string
	cleanupOnce sync.Once
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	cfg := loadSuiteConfig(t)
	client, err := osssdk.New(
		cfg.endpoint,
		cfg.accessKeyID,
		cfg.accessKeySecret,
		clientOptions(cfg)...,
	)
	if err != nil {
		t.Fatalf("oss.New() error = %v", err)
	}

	bucket := cfg.sharedBucket
	created := false
	if bucket == "" {
		bucket = "ossir-e2e-" + time.Now().UTC().Format("20060102150405") + "-" + randomSuffix(t, 6)
		if err := client.CreateBucket(bucket); err != nil {
			t.Fatalf("CreateBucket(%s) error = %v", bucket, err)
		}
		created = true
	}

	blobStore, err := store.NewOSSStore(store.OSSConfig{
		Endpoint:        cfg.endpoint,
		Bucket:          bucket,
		AccessKeyID:     cfg.accessKeyID,
		AccessKeySecret: cfg.accessKeySecret,
		SecurityToken:   cfg.securityToken,
		Region:          cfg.region,
		AuthVersion:     "v4",
	})
	if err != nil {
		t.Fatalf("NewOSSStore(blob) error = %v", err)
	}

	metaStore := blobStore
	testPrefix := path.Join("e2e", sanitizeName(t.Name()), randomSuffix(t, 8))
	paths := oci.Paths{
		BlobPrefix: path.Join(testPrefix, "blobs"),
		RepoPrefix: path.Join(testPrefix, "repos"),
	}
	service := oci.NewService(blobStore, metaStore, paths, 5*time.Minute)
	server := httptest.NewServer(registry.NewHandler(service))

	h := &harness{
		ctx:        context.Background(),
		client:     client,
		bucket:     bucket,
		created:    created,
		blobStore:  blobStore,
		metaStore:  metaStore,
		service:    service,
		paths:      paths,
		server:     server,
		repository: "demo/app",
	}

	t.Cleanup(func() {
		h.cleanup(t)
	})
	return h
}

func (h *harness) cleanup(t *testing.T) {
	t.Helper()

	h.cleanupOnce.Do(func() {
		h.server.Close()

		if h.created {
			if err := deleteAllBucketObjects(h.ctx, h.client, h.bucket); err != nil {
				t.Fatalf("deleteAllBucketObjects(%s) error = %v", h.bucket, err)
			}
			if err := h.client.DeleteBucket(h.bucket); err != nil {
				t.Fatalf("DeleteBucket(%s) error = %v", h.bucket, err)
			}
			return
		}

		if err := deletePrefix(h.ctx, h.blobStore, h.paths.BlobPrefix); err != nil {
			t.Fatalf("deletePrefix(%s) error = %v", h.paths.BlobPrefix, err)
		}
		if err := deletePrefix(h.ctx, h.metaStore, h.paths.RepoPrefix); err != nil {
			t.Fatalf("deletePrefix(%s) error = %v", h.paths.RepoPrefix, err)
		}
	})
}

func (h *harness) publish(t *testing.T, layoutPath, tag string) *oci.PublishResult {
	t.Helper()
	result, err := h.service.PublishLayout(h.ctx, oci.PublishParams{
		LayoutPath:  layoutPath,
		Repository:  h.repository,
		Tag:         tag,
		PublishedBy: "e2e",
	})
	if err != nil {
		t.Fatalf("PublishLayout(%s) error = %v", layoutPath, err)
	}
	return result
}

func (h *harness) manifestURL(tagOrDigest string) string {
	return h.server.URL + "/v2/" + h.repository + "/manifests/" + tagOrDigest
}

func (h *harness) blobURL(dgst digest.Digest) string {
	return h.server.URL + "/v2/" + h.repository + "/blobs/" + dgst.String()
}

func loadSuiteConfig(t *testing.T) *suiteConfig {
	t.Helper()
	suiteOnce.Do(func() {
		if os.Getenv("OSSIR_E2E") != "1" {
			return
		}
		suiteCfg, suiteErr = discoverSuiteConfig()
	})

	if os.Getenv("OSSIR_E2E") != "1" {
		t.Skip("set OSSIR_E2E=1 to run real OSS end-to-end tests")
	}
	if suiteErr != nil {
		t.Fatalf("load e2e config: %v", suiteErr)
	}
	return suiteCfg
}

func discoverSuiteConfig() (*suiteConfig, error) {
	cfg := &suiteConfig{
		accessKeyID:     firstEnv("OSSIR_E2E_ACCESS_KEY_ID", "OSSIR_OSS_ACCESS_KEY_ID"),
		accessKeySecret: firstEnv("OSSIR_E2E_ACCESS_KEY_SECRET", "OSSIR_OSS_ACCESS_KEY_SECRET"),
		securityToken:   firstEnv("OSSIR_E2E_SECURITY_TOKEN", "OSSIR_OSS_SECURITY_TOKEN"),
		region:          firstEnv("OSSIR_E2E_REGION", "OSSIR_OSS_REGION"),
		endpoint:        firstEnv("OSSIR_E2E_ENDPOINT", "OSSIR_OSS_ENDPOINT"),
		sharedBucket:    os.Getenv("OSSIR_E2E_BUCKET"),
	}

	if cfg.accessKeyID == "" || cfg.accessKeySecret == "" || cfg.region == "" {
		fileCfg, err := loadAliyunCLIConfig()
		if err == nil {
			if cfg.accessKeyID == "" {
				cfg.accessKeyID = fileCfg.accessKeyID
			}
			if cfg.accessKeySecret == "" {
				cfg.accessKeySecret = fileCfg.accessKeySecret
			}
			if cfg.region == "" {
				cfg.region = fileCfg.region
			}
		}
	}

	if cfg.endpoint == "" && cfg.region != "" {
		cfg.endpoint = "https://oss-" + cfg.region + ".aliyuncs.com"
	}

	switch {
	case cfg.accessKeyID == "":
		return nil, fmt.Errorf("missing access key id")
	case cfg.accessKeySecret == "":
		return nil, fmt.Errorf("missing access key secret")
	case cfg.region == "":
		return nil, fmt.Errorf("missing region")
	case cfg.endpoint == "":
		return nil, fmt.Errorf("missing endpoint")
	}

	return cfg, nil
}

func loadAliyunCLIConfig() (*suiteConfig, error) {
	type profile struct {
		Name            string `json:"name"`
		Mode            string `json:"mode"`
		AccessKeyID     string `json:"access_key_id"`
		AccessKeySecret string `json:"access_key_secret"`
		RegionID        string `json:"region_id"`
	}
	type config struct {
		Profiles []profile `json:"profiles"`
	}

	path := filepath.Join(os.Getenv("HOME"), ".aliyun", "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	for _, profile := range cfg.Profiles {
		if profile.Name == "default" && strings.EqualFold(profile.Mode, "AK") {
			return &suiteConfig{
				accessKeyID:     profile.AccessKeyID,
				accessKeySecret: profile.AccessKeySecret,
				region:          profile.RegionID,
			}, nil
		}
	}
	return nil, fmt.Errorf("default AK profile not found in ~/.aliyun/config.json")
}

func createLayout(t *testing.T, variants []variant) *layoutFixture {
	t.Helper()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "blobs", "sha256"), 0o755); err != nil {
		t.Fatalf("MkdirAll layout blobs: %v", err)
	}
	writeJSONFile(t, filepath.Join(root, ociv1.ImageLayoutFile), map[string]string{
		"imageLayoutVersion": ociv1.ImageLayoutVersion,
	})

	index := ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageIndex,
	}
	fixture := &layoutFixture{
		root:      root,
		layerData: make(map[digest.Digest][]byte),
	}

	for _, v := range variants {
		layerDesc := writeBlob(t, root, ociv1.MediaTypeImageLayer, []byte(v.layerContent))
		configDesc := writeBlob(t, root, ociv1.MediaTypeImageConfig, mustJSON(t, map[string]any{
			"architecture": v.architecture,
			"os":           v.os,
			"rootfs": map[string]any{
				"type":     "layers",
				"diff_ids": []string{layerDesc.Digest.String()},
			},
		}))
		manifestDesc := writeBlob(t, root, ociv1.MediaTypeImageManifest, mustJSON(t, ociv1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociv1.MediaTypeImageManifest,
			Config:    configDesc,
			Layers:    []ociv1.Descriptor{layerDesc},
		}))
		manifestDesc.Platform = &ociv1.Platform{
			OS:           v.os,
			Architecture: v.architecture,
		}
		index.Manifests = append(index.Manifests, manifestDesc)
		fixture.layerData[layerDesc.Digest] = []byte(v.layerContent)
		fixture.layerDigests = append(fixture.layerDigests, layerDesc.Digest)
	}

	indexBytes := mustJSON(t, index)
	indexDesc := writeBlob(t, root, ociv1.MediaTypeImageIndex, indexBytes)
	indexDesc.Annotations = map[string]string{
		ociv1.AnnotationRefName: "latest",
	}
	fixture.indexDesc = indexDesc
	fixture.indexBytes = indexBytes

	writeJSONFile(t, filepath.Join(root, ociv1.ImageIndexFile), ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []ociv1.Descriptor{indexDesc},
	})

	return fixture
}

func stageLayoutBlobs(ctx context.Context, t *testing.T, h *harness, fixture *layoutFixture, delay time.Duration) []ociv1.Descriptor {
	t.Helper()
	layout, err := oci.OpenLayout(fixture.root)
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
	for _, descriptor := range descriptors {
		data, err := layout.ReadBlob(descriptor.Digest)
		if err != nil {
			t.Fatalf("ReadBlob(%s) error = %v", descriptor.Digest, err)
		}
		err = store.PutBytes(ctx, h.blobStore, h.paths.Blob(descriptor.Digest), data, store.PutOptions{
			ContentType: descriptor.MediaType,
			NoOverwrite: true,
		})
		if err != nil && !store.IsAlreadyExists(err) {
			t.Fatalf("stage blob %s error = %v", descriptor.Digest, err)
		}
		if delay > 0 {
			time.Sleep(delay)
		}
	}
	return descriptors
}

func deletePrefix(ctx context.Context, st store.ObjectStore, prefix string) error {
	objects, err := listAll(ctx, st, prefix)
	if err != nil {
		return err
	}
	for _, object := range objects {
		if err := st.Delete(ctx, object.Key); err != nil {
			return err
		}
	}
	return nil
}

func deleteAllBucketObjects(ctx context.Context, client *osssdk.Client, bucketName string) error {
	bucket, err := client.Bucket(bucketName)
	if err != nil {
		return err
	}
	var continuation string
	for {
		options := []osssdk.Option{osssdk.MaxKeys(1000), osssdk.WithContext(ctx)}
		if continuation != "" {
			options = append(options, osssdk.ContinuationToken(continuation))
		}
		result, err := bucket.ListObjectsV2(options...)
		if err != nil {
			return err
		}
		for _, object := range result.Objects {
			if err := bucket.DeleteObject(object.Key, osssdk.WithContext(ctx)); err != nil {
				return err
			}
		}
		if result.NextContinuationToken == "" {
			return nil
		}
		continuation = result.NextContinuationToken
	}
}

func listAll(ctx context.Context, st store.ObjectStore, prefix string) ([]store.ObjectInfo, error) {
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
	if err := os.WriteFile(path, mustJSON(t, value), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func writeBlob(t *testing.T, root, mediaType string, data []byte) ociv1.Descriptor {
	t.Helper()
	dgst := digest.FromBytes(data)
	blobPath := filepath.Join(root, "blobs", dgst.Algorithm().String(), dgst.Encoded())
	if err := os.MkdirAll(filepath.Dir(blobPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(blobPath), err)
	}
	if err := os.WriteFile(blobPath, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", blobPath, err)
	}
	return ociv1.Descriptor{
		MediaType: mediaType,
		Digest:    dgst,
		Size:      int64(len(data)),
	}
}

func clientOptions(cfg *suiteConfig) []osssdk.ClientOption {
	options := []osssdk.ClientOption{osssdk.Region(cfg.region), osssdk.AuthVersion(osssdk.AuthV4)}
	if cfg.securityToken != "" {
		options = append(options, osssdk.SecurityToken(cfg.securityToken))
	}
	return options
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

func sanitizeName(name string) string {
	replacer := strings.NewReplacer("/", "-", " ", "-", "_", "-", ":", "-", ".", "-")
	return strings.ToLower(replacer.Replace(name))
}

func randomSuffix(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand.Read() error = %v", err)
	}
	return hex.EncodeToString(buf)[:n]
}

func getWithoutRedirect(t *testing.T, url string) *http.Response {
	t.Helper()
	client := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 30 * time.Second,
	}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s error = %v", url, err)
	}
	return resp
}

func mustReadJSON[T any](t *testing.T, ctx context.Context, st store.ObjectStore, key string) T {
	t.Helper()

	result, err := st.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get(%s) error = %v", key, err)
	}
	defer result.Body.Close()

	data, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatalf("ReadAll(%s) error = %v", key, err)
	}

	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("json.Unmarshal(%s) error = %v", key, err)
	}
	return value
}

func getBodyBytes(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s error = %v", url, err)
	}
	defer resp.Body.Close()
	data := new(bytes.Buffer)
	if _, err := data.ReadFrom(resp.Body); err != nil {
		t.Fatalf("ReadFrom(%s) error = %v", url, err)
	}
	return data.Bytes()
}

func collectLayoutDescriptors(t *testing.T, fixture *layoutFixture) []ociv1.Descriptor {
	t.Helper()

	layout, err := oci.OpenLayout(fixture.root)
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

type variant struct {
	os           string
	architecture string
	layerContent string
}

type layoutFixture struct {
	root         string
	indexDesc    ociv1.Descriptor
	indexBytes   []byte
	layerDigests []digest.Digest
	layerData    map[digest.Digest][]byte
}
