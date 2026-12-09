package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cloudcarver/ossir/internal/app"
	"github.com/cloudcarver/ossir/internal/oci"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return usage()
	}

	switch args[0] {
	case "push":
		return runPush(args[1:])
	case "delete-tag":
		return runDeleteTag(args[1:])
	case "delete-repo":
		return runDeleteRepo(args[1:])
	case "refresh-tags-index":
		return runRefreshTagsIndex(args[1:])
	case "gc":
		return runGC(args[1:])
	case "help", "-h", "--help":
		return usage()
	default:
		return fmt.Errorf("unknown command %q\n\n%s", args[0], usageText())
	}
}

func runPush(args []string) error {
	cfg := app.ConfigFromEnv()
	fs := newFlagSet("push")

	var params oci.PublishParams
	fs.StringVar(&params.LayoutPath, "layout", "", "local OCI image layout directory")
	fs.StringVar(&params.Repository, "repo", "", "remote repository name")
	fs.StringVar(&params.Tag, "tag", "", "remote tag name")
	fs.StringVar(&params.SourceRef, "source-ref", "", "source reference in index.json annotations")
	fs.StringVar(&params.SourceDigest, "source-digest", "", "source descriptor digest from index.json")
	fs.StringVar(&params.PublishedBy, "published-by", os.Getenv("USER"), "publisher identity recorded in metadata")
	fs.IntVar(&params.UploadConcurrency, "concurrency", 0, "number of blobs to upload in parallel; default is min(blob count, 2*CPU)")
	quiet := fs.Bool("quiet", false, "suppress per-blob progress output")

	service, err := newServiceFromFlags(fs, &cfg, args)
	if err != nil {
		return err
	}
	if !*quiet {
		params.Progress = newPushProgressPrinter(os.Stderr).Handle
	}

	result, err := service.PublishLayout(context.Background(), params)
	if err != nil {
		return err
	}

	fmt.Printf("published %s:%s\n", result.Repository, result.Tag)
	fmt.Printf("revision: %s\n", result.Revision)
	fmt.Printf("target: %s %s\n", result.Target.MediaType, result.Target.Digest)
	fmt.Printf("blobs: uploaded=%d skipped=%d\n", result.UploadedBlobs, result.SkippedBlobs)
	if result.Warning != "" {
		fmt.Printf("warning: %s\n", result.Warning)
	}
	return nil
}

type pushProgressPrinter struct {
	out           io.Writer
	refresh       bool
	mu            sync.Mutex
	order         []string
	lines         map[string]progressLine
	renderedLines int
	lastRender    time.Time
}

type progressLine struct {
	short          string
	status         oci.PublishProgressStatus
	bytesCompleted int64
	bytesTotal     int64
	retryAttempt   int
	retryDelay     time.Duration
	err            string
	completed      int
	uploaded       int
	skipped        int
	total          int
}

func newPushProgressPrinter(out io.Writer) *pushProgressPrinter {
	return &pushProgressPrinter{
		out:     out,
		refresh: isTerminal(out),
		lines:   make(map[string]progressLine),
	}
}

func (p *pushProgressPrinter) Handle(event oci.PublishProgressEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := event.Descriptor.Digest.String()
	if _, ok := p.lines[key]; !ok {
		p.order = append(p.order, key)
	}
	line := progressLine{
		short:          shortDigest(key),
		status:         event.Status,
		bytesCompleted: event.BytesCompleted,
		bytesTotal:     event.BytesTotal,
		retryAttempt:   event.RetryAttempt,
		retryDelay:     event.RetryDelay,
		err:            event.Error,
		completed:      event.Completed,
		uploaded:       event.Uploaded,
		skipped:        event.Skipped,
		total:          event.Total,
	}
	p.lines[key] = line

	if !p.refresh {
		if event.Status == oci.PublishProgressUploading && event.BytesCompleted > 0 && event.BytesCompleted < event.BytesTotal && time.Since(p.lastRender) < 500*time.Millisecond {
			return
		}
		fmt.Fprintf(p.out, "%s (%d/%d done)\n", formatProgressLine(line), event.Completed, event.Total)
		p.lastRender = time.Now()
		return
	}

	now := time.Now()
	if event.Status == oci.PublishProgressUploading && event.BytesCompleted > 0 && event.BytesCompleted < event.BytesTotal && now.Sub(p.lastRender) < 250*time.Millisecond {
		return
	}
	p.render()
	p.lastRender = now
}

func (p *pushProgressPrinter) render() {
	lines := p.snapshotLines()
	if p.refresh && p.renderedLines > 0 {
		fmt.Fprintf(p.out, "\x1b[%dA\x1b[J", p.renderedLines)
	}
	for _, line := range lines {
		fmt.Fprintln(p.out, line)
	}
	p.renderedLines = len(lines)
}

func (p *pushProgressPrinter) snapshotLines() []string {
	completed, uploaded, skipped, total := 0, 0, 0, 0
	for _, line := range p.lines {
		if line.completed > completed {
			completed = line.completed
			uploaded = line.uploaded
			skipped = line.skipped
			total = line.total
		}
	}
	if total == 0 {
		for _, line := range p.lines {
			total = line.total
			break
		}
	}

	out := []string{fmt.Sprintf("pushing blobs: %d/%d done, uploaded=%d skipped=%d", completed, total, uploaded, skipped)}
	for _, key := range p.order {
		line := p.lines[key]
		out = append(out, formatProgressLine(line))
	}
	return out
}

func formatProgressLine(line progressLine) string {
	switch line.status {
	case oci.PublishProgressUploaded:
		return fmt.Sprintf("%s: pushed %s", line.short, formatBytes(line.bytesTotal))
	case oci.PublishProgressSkipped:
		return fmt.Sprintf("%s: already exists", line.short)
	case oci.PublishProgressRetrying:
		return fmt.Sprintf("%s: retrying attempt=%d next=%s error=%s", line.short, line.retryAttempt, formatDuration(line.retryDelay), compactError(line.err))
	default:
		if line.bytesTotal > 0 {
			return fmt.Sprintf("%s: pushing %s/%s", line.short, formatBytes(line.bytesCompleted), formatBytes(line.bytesTotal))
		}
		return fmt.Sprintf("%s: pushing", line.short)
	}
}

func isTerminal(out io.Writer) bool {
	file, ok := out.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func shortDigest(dgst string) string {
	encoded := dgst
	if i := strings.IndexByte(dgst, ':'); i >= 0 {
		encoded = dgst[i+1:]
	}
	if len(encoded) > 12 {
		return encoded[:12]
	}
	return encoded
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	for _, suffix := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%.1f PiB", value/unit)
}

func formatDuration(d time.Duration) string {
	if d < time.Second {
		return d.String()
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func compactError(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > 96 {
		return value[:93] + "..."
	}
	return value
}

func runDeleteTag(args []string) error {
	cfg := app.ConfigFromEnv()
	fs := newFlagSet("delete-tag")
	var repository, tag string
	fs.StringVar(&repository, "repo", "", "remote repository name")
	fs.StringVar(&tag, "tag", "", "remote tag name")

	service, err := newServiceFromFlags(fs, &cfg, args)
	if err != nil {
		return err
	}

	result, err := service.DeleteTag(context.Background(), repository, tag)
	if err != nil {
		return err
	}

	if result.Deleted {
		fmt.Printf("deleted tag %s:%s\n", result.Repository, result.Tag)
	} else {
		fmt.Printf("tag already absent %s:%s\n", result.Repository, result.Tag)
	}
	if result.Warning != "" {
		fmt.Printf("warning: %s\n", result.Warning)
	}
	return nil
}

func runDeleteRepo(args []string) error {
	cfg := app.ConfigFromEnv()
	fs := newFlagSet("delete-repo")
	var repository string
	fs.StringVar(&repository, "repo", "", "remote repository name")

	service, err := newServiceFromFlags(fs, &cfg, args)
	if err != nil {
		return err
	}

	result, err := service.DeleteRepository(context.Background(), repository)
	if err != nil {
		return err
	}

	fmt.Printf("deleted repository refs %s\n", result.Repository)
	fmt.Printf("deleted tags: %d\n", result.DeletedTags)
	if result.Warning != "" {
		fmt.Printf("warning: %s\n", result.Warning)
	}
	return nil
}

func runRefreshTagsIndex(args []string) error {
	cfg := app.ConfigFromEnv()
	fs := newFlagSet("refresh-tags-index")
	var repository string
	fs.StringVar(&repository, "repo", "", "remote repository name")

	service, err := newServiceFromFlags(fs, &cfg, args)
	if err != nil {
		return err
	}

	result, err := service.RebuildTagsIndex(context.Background(), repository)
	if err != nil {
		return err
	}

	fmt.Printf("rebuilt tags-index for %s\n", result.Repository)
	fmt.Printf("tags: %d\n", len(result.Tags))
	if len(result.Tags) > 0 {
		fmt.Println(strings.Join(result.Tags, "\n"))
	}
	return nil
}

func runGC(args []string) error {
	cfg := app.ConfigFromEnv()
	fs := newFlagSet("gc")
	var (
		gracePeriod time.Duration
		dryRun      bool
	)
	fs.DurationVar(&gracePeriod, "grace-period", 24*time.Hour, "minimum age before unreachable metadata/blob can be deleted")
	fs.BoolVar(&dryRun, "dry-run", false, "report deletions without removing anything")

	service, err := newServiceFromFlags(fs, &cfg, args)
	if err != nil {
		return err
	}

	result, err := service.SweepOrphanBlobs(context.Background(), oci.SweepOptions{
		GracePeriod: gracePeriod,
		DryRun:      dryRun,
	})
	if err != nil {
		return err
	}

	fmt.Printf("gc complete (dry-run=%t)\n", dryRun)
	fmt.Printf("currents: scanned=%d\n", result.ScannedCurrents)
	fmt.Printf("revisions: scanned=%d reachable=%d deleted=%d protected=%d\n", result.ScannedRevisions, result.ReachableRevisions, result.DeletedRevisions, result.ProtectedRevisions)
	fmt.Printf("blobs: scanned=%d reachable=%d deleted=%d protected=%d\n", result.ScannedBlobs, result.ReachableBlobs, result.DeletedBlobs, result.ProtectedBlobs)
	return nil
}

func newServiceFromFlags(fs *flag.FlagSet, cfg *app.Config, args []string) (*oci.Service, error) {
	bindStoreFlags(fs, cfg)
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return app.NewService(*cfg)
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func bindStoreFlags(fs *flag.FlagSet, cfg *app.Config) {
	fs.StringVar(&cfg.Endpoint, "endpoint", cfg.Endpoint, "OSS endpoint")
	fs.StringVar(&cfg.Region, "region", cfg.Region, "OSS region for v4 signing")
	fs.StringVar(&cfg.AuthVersion, "auth-version", cfg.AuthVersion, "OSS auth version: v1, v2, or v4")
	bindCredentialFlag(fs, &cfg.AccessKeyID, "access-key-id", "OSS access key ID (defaults to $OSSIR_OSS_ACCESS_KEY_ID)")
	bindCredentialFlag(fs, &cfg.AccessKeySecret, "access-key-secret", "OSS access key secret (defaults to $OSSIR_OSS_ACCESS_KEY_SECRET)")
	bindCredentialFlag(fs, &cfg.SecurityToken, "security-token", "OSS security token (defaults to $OSSIR_OSS_SECURITY_TOKEN)")
	fs.StringVar(&cfg.BlobsBucket, "blobs-bucket", cfg.BlobsBucket, "OSS bucket for immutable blobs")
	fs.StringVar(&cfg.MetaBucket, "meta-bucket", cfg.MetaBucket, "OSS bucket for mutable metadata")
	fs.StringVar(&cfg.BlobPrefix, "blob-prefix", cfg.BlobPrefix, "blob object prefix")
	fs.StringVar(&cfg.RepoPrefix, "repo-prefix", cfg.RepoPrefix, "repository metadata prefix")
}

func bindCredentialFlag(fs *flag.FlagSet, dst *string, name, usage string) {
	// Register only a setter so the flag's printable default never contains a credential.
	fs.Func(name, usage, func(value string) error {
		*dst = value
		return nil
	})
}

func usage() error {
	fmt.Fprint(os.Stderr, usageText())
	return flag.ErrHelp
}

func usageText() string {
	return `ossir manages OCI content in OSS.

Usage:
  ossir push --layout ./oci --repo example/app --tag latest
  ossir delete-tag --repo example/app --tag latest
  ossir delete-repo --repo example/app
  ossir refresh-tags-index --repo example/app
  ossir gc --grace-period 24h

Configuration comes from flags or environment variables:
  OSSIR_OSS_ENDPOINT
  OSSIR_OSS_REGION
  OSSIR_OSS_AUTH_VERSION
  OSSIR_OSS_ACCESS_KEY_ID
  OSSIR_OSS_ACCESS_KEY_SECRET
  OSSIR_OSS_SECURITY_TOKEN
  OSSIR_OSS_BLOBS_BUCKET
  OSSIR_OSS_META_BUCKET
  OSSIR_BLOB_PREFIX
  OSSIR_REPO_PREFIX
`
}
