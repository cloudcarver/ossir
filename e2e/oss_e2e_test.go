package e2e

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"

	"github.com/cloudcarver/ossir/internal/oci"
	"github.com/cloudcarver/ossir/internal/store"
)

func TestE2EPullMultiPlatformFromRealOSS(t *testing.T) {
	h := newHarness(t)
	layout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "layer-amd64"},
		{os: "linux", architecture: "arm64", layerContent: "layer-arm64"},
	})
	result := h.publish(t, layout.root, "latest")

	resp, err := http.Get(h.server.URL + "/v2/")
	if err != nil {
		t.Fatalf("GET /v2/ error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/ status = %d, want 200", resp.StatusCode)
	}

	resp, err = http.Get(h.manifestURL("latest"))
	if err != nil {
		t.Fatalf("GET manifest by tag error = %v", err)
	}
	defer resp.Body.Close()
	manifestBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll manifest error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest by tag status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Docker-Content-Digest"); got != result.Target.Digest.String() {
		t.Fatalf("Docker-Content-Digest = %s, want %s", got, result.Target.Digest)
	}
	if !bytes.Equal(manifestBytes, layout.indexBytes) {
		t.Fatalf("manifest bytes mismatch")
	}

	resp, err = http.Get(h.manifestURL(result.Target.Digest.String()))
	if err != nil {
		t.Fatalf("GET manifest by digest error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest by digest status = %d, want 200", resp.StatusCode)
	}

	req, err := http.NewRequest(http.MethodHead, h.blobURL(layout.layerDigests[0]), nil)
	if err != nil {
		t.Fatalf("NewRequest(HEAD blob) error = %v", err)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HEAD blob error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD blob status = %d, want 200", resp.StatusCode)
	}

	redirect := getWithoutRedirect(t, h.blobURL(layout.layerDigests[0]))
	defer redirect.Body.Close()
	if redirect.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("GET blob status = %d, want 307", redirect.StatusCode)
	}
	location := redirect.Header.Get("Location")
	if location == "" {
		t.Fatalf("GET blob missing Location header")
	}
	if !strings.Contains(location, ".aliyuncs.com/") {
		t.Fatalf("GET blob Location = %s, want OSS signed URL", location)
	}

	body := getBodyBytes(t, location)
	if !bytes.Equal(body, layout.layerData[layout.layerDigests[0]]) {
		t.Fatalf("blob body mismatch")
	}
}

func TestE2EConcurrentBlobPutForbidOverwrite(t *testing.T) {
	h := newHarness(t)
	payload := []byte("same-content")
	dgst := digest.FromBytes(payload)
	key := h.paths.Blob(dgst)

	const writers = 8
	var (
		wg            sync.WaitGroup
		successes     int
		alreadyExists int
		mu            sync.Mutex
	)
	start := make(chan struct{})

	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := store.PutBytes(h.ctx, h.blobStore, key, payload, store.PutOptions{
				ContentType: "application/octet-stream",
				NoOverwrite: true,
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case store.IsAlreadyExists(err):
				alreadyExists++
			default:
				t.Errorf("unexpected write error: %v", err)
			}
		}()
	}

	close(start)
	wg.Wait()

	if successes != 1 {
		t.Fatalf("successes = %d, want 1", successes)
	}
	if alreadyExists != writers-1 {
		t.Fatalf("alreadyExists = %d, want %d", alreadyExists, writers-1)
	}
}

func TestE2EConcurrentPublishSameTagLastWriterWins(t *testing.T) {
	h := newHarness(t)
	layoutA := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "publish-a"},
	})
	layoutB := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "publish-b"},
	})

	var (
		wg      sync.WaitGroup
		errs    = make(chan error, 2)
		results = make(chan string, 2)
	)
	start := make(chan struct{})

	publish := func(layoutPath string) {
		defer wg.Done()
		<-start
		result, err := h.service.PublishLayout(h.ctx, oci.PublishParams{
			LayoutPath:  layoutPath,
			Repository:  h.repository,
			Tag:         "latest",
			PublishedBy: "e2e",
		})
		if err != nil {
			errs <- err
			return
		}
		results <- result.Target.Digest.String()
	}

	wg.Add(2)
	go publish(layoutA.root)
	go publish(layoutB.root)
	close(start)
	wg.Wait()
	close(errs)
	close(results)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent publish error = %v", err)
		}
	}

	expected := map[string]struct{}{
		layoutA.indexDesc.Digest.String(): {},
		layoutB.indexDesc.Digest.String(): {},
	}

	resp, err := http.Get(h.manifestURL("latest"))
	if err != nil {
		t.Fatalf("GET latest error = %v", err)
	}
	resp.Body.Close()
	got := resp.Header.Get("Docker-Content-Digest")
	if _, ok := expected[got]; !ok {
		t.Fatalf("final tag digest = %s, want one of published digests", got)
	}
}

func TestE2EReadTagWhileUploadingNewBlobs(t *testing.T) {
	h := newHarness(t)
	oldLayout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "stable-old"},
	})
	newLayout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "candidate-new"},
	})

	oldResult := h.publish(t, oldLayout.root, "latest")

	done := make(chan struct{})
	go func() {
		stageLayoutBlobs(h.ctx, t, h, newLayout, 150*time.Millisecond)
		close(done)
	}()

	timeout := time.After(20 * time.Second)
	for {
		select {
		case <-done:
			goto staged
		case <-timeout:
			t.Fatal("timed out waiting for staged upload")
		default:
			resp, err := http.Get(h.manifestURL("latest"))
			if err != nil {
				t.Fatalf("GET latest during staged upload error = %v", err)
			}
			resp.Body.Close()
			if got := resp.Header.Get("Docker-Content-Digest"); got != oldResult.Target.Digest.String() {
				t.Fatalf("tag digest changed before current switch: got %s want %s", got, oldResult.Target.Digest)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

staged:
	resp, err := http.Get(h.manifestURL("latest"))
	if err != nil {
		t.Fatalf("GET latest after staged upload error = %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Docker-Content-Digest"); got != oldResult.Target.Digest.String() {
		t.Fatalf("tag digest after staged upload = %s, want %s", got, oldResult.Target.Digest)
	}

	newResult := h.publish(t, newLayout.root, "latest")
	if newResult.SkippedBlobs == 0 {
		t.Fatalf("SkippedBlobs = 0, want previously staged blobs to be reused")
	}

	resp, err = http.Get(h.manifestURL("latest"))
	if err != nil {
		t.Fatalf("GET latest after publish error = %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Docker-Content-Digest"); got != newResult.Target.Digest.String() {
		t.Fatalf("tag digest after publish = %s, want %s", got, newResult.Target.Digest)
	}
}

func TestE2EInterruptedWriteRecoverySweepOrphans(t *testing.T) {
	h := newHarness(t)
	stable := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "reachable"},
	})
	orphan := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "orphan-a"},
		{os: "linux", architecture: "arm64", layerContent: "orphan-b"},
	})

	stableResult := h.publish(t, stable.root, "latest")
	orphanDescriptors := stageLayoutBlobs(h.ctx, t, h, orphan, 0)

	protected, err := h.service.SweepOrphanBlobs(h.ctx, oci.SweepOptions{
		GracePeriod: time.Hour,
	})
	if err != nil {
		t.Fatalf("SweepOrphanBlobs(protected) error = %v", err)
	}
	if protected.DeletedBlobs != 0 {
		t.Fatalf("DeletedBlobs with grace = %d, want 0", protected.DeletedBlobs)
	}
	if protected.ProtectedBlobs == 0 {
		t.Fatalf("ProtectedBlobs with grace = 0, want orphan blobs to be protected")
	}

	time.Sleep(2 * time.Second)
	swept, err := h.service.SweepOrphanBlobs(h.ctx, oci.SweepOptions{
		GracePeriod: time.Second,
	})
	if err != nil {
		t.Fatalf("SweepOrphanBlobs(delete) error = %v", err)
	}
	if swept.DeletedBlobs == 0 {
		t.Fatalf("DeletedBlobs = 0, want orphan blobs deleted")
	}

	for _, descriptor := range orphanDescriptors {
		exists, err := h.blobStore.Exists(h.ctx, h.paths.Blob(descriptor.Digest))
		if err != nil {
			t.Fatalf("Exists(%s) error = %v", descriptor.Digest, err)
		}
		if exists {
			t.Fatalf("orphan blob %s still exists after sweep", descriptor.Digest)
		}
	}

	resp, err := http.Get(h.manifestURL("latest"))
	if err != nil {
		t.Fatalf("GET latest after sweep error = %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Docker-Content-Digest"); got != stableResult.Target.Digest.String() {
		t.Fatalf("reachable tag digest after sweep = %s, want %s", got, stableResult.Target.Digest)
	}
}

func TestE2ETagsIndexRebuildAndDelete(t *testing.T) {
	h := newHarness(t)
	layout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "tag-index"},
	})

	h.publish(t, layout.root, "latest")
	h.publish(t, layout.root, "stable")

	exists, err := h.metaStore.Exists(h.ctx, h.paths.TagsIndex(h.repository))
	if err != nil {
		t.Fatalf("Exists(tags-index after publish) error = %v", err)
	}
	if exists {
		t.Fatalf("tags-index exists after publish, want invalidated")
	}

	rebuilt, err := h.service.RebuildTagsIndex(h.ctx, h.repository)
	if err != nil {
		t.Fatalf("RebuildTagsIndex() error = %v", err)
	}
	if !slices.Equal(rebuilt.Tags, []string{"latest", "stable"}) {
		t.Fatalf("RebuildTagsIndex tags = %v, want [latest stable]", rebuilt.Tags)
	}

	index := mustReadJSON[oci.TagsIndex](t, h.ctx, h.metaStore, h.paths.TagsIndex(h.repository))
	if !slices.Equal(index.Tags, []string{"latest", "stable"}) {
		t.Fatalf("stored tags-index = %v, want [latest stable]", index.Tags)
	}

	deleted, err := h.service.DeleteTag(h.ctx, h.repository, "stable")
	if err != nil {
		t.Fatalf("DeleteTag(stable) error = %v", err)
	}
	if !deleted.Deleted {
		t.Fatalf("DeleteTag(stable).Deleted = false, want true")
	}

	resp := getWithoutRedirect(t, h.manifestURL("stable"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET stable after delete status = %d, want 404", resp.StatusCode)
	}

	exists, err = h.metaStore.Exists(h.ctx, h.paths.TagsIndex(h.repository))
	if err != nil {
		t.Fatalf("Exists(tags-index after delete) error = %v", err)
	}
	if exists {
		t.Fatalf("tags-index exists after delete, want invalidated")
	}

	rebuilt, err = h.service.RebuildTagsIndex(h.ctx, h.repository)
	if err != nil {
		t.Fatalf("RebuildTagsIndex(after delete) error = %v", err)
	}
	if !slices.Equal(rebuilt.Tags, []string{"latest"}) {
		t.Fatalf("RebuildTagsIndex(after delete) tags = %v, want [latest]", rebuilt.Tags)
	}
}

func TestE2EDeleteTagGCSweepsUnreachableContent(t *testing.T) {
	h := newHarness(t)
	stable := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "repo-stable"},
	})
	ephemeral := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "repo-ephemeral"},
	})

	stableResult := h.publish(t, stable.root, "stable")
	ephemeralResult := h.publish(t, ephemeral.root, "latest")
	ephemeralDescriptors := collectLayoutDescriptors(t, ephemeral)

	deleted, err := h.service.DeleteTag(h.ctx, h.repository, "latest")
	if err != nil {
		t.Fatalf("DeleteTag(latest) error = %v", err)
	}
	if !deleted.Deleted {
		t.Fatalf("DeleteTag(latest).Deleted = false, want true")
	}

	resp := getWithoutRedirect(t, h.manifestURL("latest"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET latest after delete status = %d, want 404", resp.StatusCode)
	}

	resp = getWithoutRedirect(t, h.manifestURL("stable"))
	resp.Body.Close()
	if got := resp.Header.Get("Docker-Content-Digest"); got != stableResult.Target.Digest.String() {
		t.Fatalf("stable digest after latest delete = %s, want %s", got, stableResult.Target.Digest)
	}

	time.Sleep(2 * time.Second)
	swept, err := h.service.SweepOrphanBlobs(h.ctx, oci.SweepOptions{
		GracePeriod: time.Second,
	})
	if err != nil {
		t.Fatalf("SweepOrphanBlobs() error = %v", err)
	}
	if swept.DeletedRevisions == 0 {
		t.Fatalf("DeletedRevisions = 0, want deleted latest revision")
	}
	if swept.DeletedBlobs == 0 {
		t.Fatalf("DeletedBlobs = 0, want deleted latest blobs")
	}

	revisionKey := h.paths.TagRevision(h.repository, "latest", ephemeralResult.Revision)
	revisionExists, err := h.metaStore.Exists(h.ctx, revisionKey)
	if err != nil {
		t.Fatalf("Exists(%s) error = %v", revisionKey, err)
	}
	if revisionExists {
		t.Fatalf("deleted tag revision %s still exists after sweep", revisionKey)
	}

	for _, descriptor := range ephemeralDescriptors {
		exists, err := h.blobStore.Exists(h.ctx, h.paths.Blob(descriptor.Digest))
		if err != nil {
			t.Fatalf("Exists(blob %s) error = %v", descriptor.Digest, err)
		}
		if exists {
			t.Fatalf("deleted tag blob %s still exists after sweep", descriptor.Digest)
		}
	}

	stableResp := getWithoutRedirect(t, h.manifestURL("stable"))
	stableResp.Body.Close()
	if got := stableResp.Header.Get("Docker-Content-Digest"); got != stableResult.Target.Digest.String() {
		t.Fatalf("stable digest after sweep = %s, want %s", got, stableResult.Target.Digest)
	}
}

func TestE2EWriteWhileDeletingSameTag(t *testing.T) {
	h := newHarness(t)
	oldLayout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "delete-race-old"},
	})
	newLayout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "delete-race-new"},
	})

	oldResult := h.publish(t, oldLayout.root, "latest")
	newDescriptors := collectLayoutDescriptors(t, newLayout)
	stageLayoutBlobs(h.ctx, t, h, newLayout, 0)

	start := make(chan struct{})
	var (
		wg         sync.WaitGroup
		publishMu  sync.Mutex
		published  *oci.PublishResult
		publishErr error
		deleteErr  error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		result, err := h.service.PublishLayout(h.ctx, oci.PublishParams{
			LayoutPath:  newLayout.root,
			Repository:  h.repository,
			Tag:         "latest",
			PublishedBy: "e2e",
		})
		publishMu.Lock()
		published = result
		publishErr = err
		publishMu.Unlock()
	}()
	go func() {
		defer wg.Done()
		<-start
		deleteErr = deleteTagWithRetry(h, "latest")
	}()

	close(start)
	wg.Wait()

	if publishErr != nil {
		t.Fatalf("PublishLayout(concurrent) error = %v", publishErr)
	}
	if deleteErr != nil {
		t.Fatalf("DeleteTag(concurrent) error = %v", deleteErr)
	}

	resp := getWithoutRedirect(t, h.manifestURL("latest"))
	resp.Body.Close()

	time.Sleep(2 * time.Second)
	swept, err := h.service.SweepOrphanBlobs(h.ctx, oci.SweepOptions{
		GracePeriod: time.Second,
	})
	if err != nil {
		t.Fatalf("SweepOrphanBlobs() error = %v", err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		if published == nil {
			t.Fatalf("final tag is readable but publish result is nil")
		}
		if got := resp.Header.Get("Docker-Content-Digest"); got != published.Target.Digest.String() {
			t.Fatalf("final digest = %s, want published digest %s", got, published.Target.Digest)
		}
		oldExists, err := h.blobStore.Exists(h.ctx, h.paths.Blob(oldLayout.layerDigests[0]))
		if err != nil {
			t.Fatalf("Exists(old blob) error = %v", err)
		}
		if oldExists {
			t.Fatalf("old blob still exists after publish wins and gc")
		}
		newExists, err := h.blobStore.Exists(h.ctx, h.paths.Blob(newLayout.layerDigests[0]))
		if err != nil {
			t.Fatalf("Exists(new blob) error = %v", err)
		}
		if !newExists {
			t.Fatalf("new blob missing after publish wins and gc")
		}
	case http.StatusNotFound:
		for _, descriptor := range newDescriptors {
			exists, err := h.blobStore.Exists(h.ctx, h.paths.Blob(descriptor.Digest))
			if err != nil {
				t.Fatalf("Exists(new descriptor %s) error = %v", descriptor.Digest, err)
			}
			if exists {
				t.Fatalf("new orphan blob %s still exists after delete wins and gc", descriptor.Digest)
			}
		}
		oldExists, err := h.blobStore.Exists(h.ctx, h.paths.Blob(oldLayout.layerDigests[0]))
		if err != nil {
			t.Fatalf("Exists(old blob after delete wins) error = %v", err)
		}
		if oldExists {
			t.Fatalf("old blob still exists after delete wins and gc")
		}
	default:
		t.Fatalf("GET latest after concurrent publish/delete status = %d, want 200 or 404", resp.StatusCode)
	}

	if swept.DeletedRevisions == 0 {
		t.Fatalf("DeletedRevisions = 0, want gc to reclaim losing revision(s)")
	}
	if swept.DeletedBlobs == 0 {
		t.Fatalf("DeletedBlobs = 0, want gc to reclaim losing blobs")
	}
	if resp.StatusCode == http.StatusOK && resp.Header.Get("Docker-Content-Digest") == oldResult.Target.Digest.String() {
		t.Fatalf("final digest unexpectedly remained old digest %s", oldResult.Target.Digest)
	}
}

func TestE2EDeleteWhileReadReturnsOnly200Or404(t *testing.T) {
	h := newHarness(t)
	layout := createLayout(t, []variant{
		{os: "linux", architecture: "amd64", layerContent: "read-while-delete"},
	})
	result := h.publish(t, layout.root, "latest")

	type observation struct {
		status int
		digest string
	}
	observations := make(chan observation, 128)
	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			default:
			}

			resp := getWithoutRedirect(t, h.manifestURL("latest"))
			observations <- observation{
				status: resp.StatusCode,
				digest: resp.Header.Get("Docker-Content-Digest"),
			}
			resp.Body.Close()

			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()

	time.Sleep(300 * time.Millisecond)
	if _, err := h.service.DeleteTag(h.ctx, h.repository, "latest"); err != nil {
		t.Fatalf("DeleteTag() error = %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	close(stop)
	wg.Wait()
	close(observations)

	var (
		saw200 bool
		saw404 bool
	)
	for obs := range observations {
		switch obs.status {
		case http.StatusOK:
			saw200 = true
			if obs.digest != result.Target.Digest.String() {
				t.Fatalf("observed digest = %s, want %s", obs.digest, result.Target.Digest)
			}
		case http.StatusNotFound:
			saw404 = true
		default:
			t.Fatalf("observed status = %d, want only 200 or 404", obs.status)
		}
	}
	if !saw200 {
		t.Fatalf("reader observed no 200 response before delete")
	}
	if !saw404 {
		t.Fatalf("reader observed no 404 response after delete")
	}
}

func deleteTagWithRetry(h *harness, tag string) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		_, err = h.service.DeleteTag(h.ctx, h.repository, tag)
		if err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 300 * time.Millisecond)
	}
	return err
}
