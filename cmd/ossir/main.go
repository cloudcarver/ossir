package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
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

	service, err := newServiceFromFlags(fs, &cfg, args)
	if err != nil {
		return err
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
	fs.StringVar(&cfg.AccessKeyID, "access-key-id", cfg.AccessKeyID, "OSS access key id")
	fs.StringVar(&cfg.AccessKeySecret, "access-key-secret", cfg.AccessKeySecret, "OSS access key secret")
	fs.StringVar(&cfg.SecurityToken, "security-token", cfg.SecurityToken, "OSS security token")
	fs.StringVar(&cfg.BlobsBucket, "blobs-bucket", cfg.BlobsBucket, "OSS bucket for immutable blobs")
	fs.StringVar(&cfg.MetaBucket, "meta-bucket", cfg.MetaBucket, "OSS bucket for mutable metadata")
	fs.StringVar(&cfg.BlobPrefix, "blob-prefix", cfg.BlobPrefix, "blob object prefix")
	fs.StringVar(&cfg.RepoPrefix, "repo-prefix", cfg.RepoPrefix, "repository metadata prefix")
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
