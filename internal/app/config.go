package app

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cloudcarver/ossir/internal/oci"
	"github.com/cloudcarver/ossir/internal/registry"
	"github.com/cloudcarver/ossir/internal/store"
)

type Config struct {
	Endpoint         string
	InternalEndpoint string
	Region           string
	AuthVersion      string
	AccessKeyID      string
	AccessKeySecret  string
	SecurityToken    string
	BlobsBucket      string
	MetaBucket       string
	BlobPrefix       string
	RepoPrefix       string
	BlobURLTTL       time.Duration
	ListenAddr       string
}

func ConfigFromEnv() Config {
	cfg := Config{
		Endpoint:         os.Getenv("OSSIR_OSS_ENDPOINT"),
		InternalEndpoint: os.Getenv("OSSIR_OSS_INTERNAL_ENDPOINT"),
		Region:           os.Getenv("OSSIR_OSS_REGION"),
		AuthVersion:      os.Getenv("OSSIR_OSS_AUTH_VERSION"),
		AccessKeyID:      os.Getenv("OSSIR_OSS_ACCESS_KEY_ID"),
		AccessKeySecret:  os.Getenv("OSSIR_OSS_ACCESS_KEY_SECRET"),
		SecurityToken:    os.Getenv("OSSIR_OSS_SECURITY_TOKEN"),
		BlobsBucket:      os.Getenv("OSSIR_OSS_BLOBS_BUCKET"),
		MetaBucket:       os.Getenv("OSSIR_OSS_META_BUCKET"),
		BlobPrefix:       os.Getenv("OSSIR_BLOB_PREFIX"),
		RepoPrefix:       os.Getenv("OSSIR_REPO_PREFIX"),
		ListenAddr:       os.Getenv("OSSIR_LISTEN_ADDR"),
	}

	if cfg.BlobPrefix == "" {
		cfg.BlobPrefix = oci.DefaultPaths().BlobPrefix
	}
	if cfg.RepoPrefix == "" {
		cfg.RepoPrefix = oci.DefaultPaths().RepoPrefix
	}
	if cfg.MetaBucket == "" {
		cfg.MetaBucket = cfg.BlobsBucket
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":8080"
	}
	if ttl := os.Getenv("OSSIR_BLOB_URL_TTL"); ttl != "" {
		if parsed, err := time.ParseDuration(ttl); err == nil {
			cfg.BlobURLTTL = parsed
		}
	} else {
		cfg.BlobURLTTL = 15 * time.Minute
	}

	return cfg
}

func LoadConfigFromEnv() (Config, error) {
	cfg := ConfigFromEnv()
	if ttl := os.Getenv("OSSIR_BLOB_URL_TTL"); ttl != "" {
		if _, err := time.ParseDuration(ttl); err != nil {
			return Config{}, fmt.Errorf("parse OSSIR_BLOB_URL_TTL: %w", err)
		}
	}
	return cfg, cfg.Validate()
}

func (c Config) Validate() error {
	switch {
	case c.Endpoint == "":
		return fmt.Errorf("OSSIR_OSS_ENDPOINT is required")
	case c.AccessKeyID == "":
		return fmt.Errorf("OSSIR_OSS_ACCESS_KEY_ID is required")
	case c.AccessKeySecret == "":
		return fmt.Errorf("OSSIR_OSS_ACCESS_KEY_SECRET is required")
	case c.BlobsBucket == "":
		return fmt.Errorf("OSSIR_OSS_BLOBS_BUCKET is required")
	case c.MetaBucket == "":
		return fmt.Errorf("OSSIR_OSS_META_BUCKET is required")
	}
	return nil
}

func (c Config) Paths() oci.Paths {
	return oci.Paths{
		BlobPrefix: c.BlobPrefix,
		RepoPrefix: c.RepoPrefix,
	}
}

func NewService(cfg Config) (*oci.Service, error) {
	blobStore, err := store.NewOSSStore(store.OSSConfig{
		Endpoint:        cfg.Endpoint,
		Bucket:          cfg.BlobsBucket,
		AccessKeyID:     cfg.AccessKeyID,
		AccessKeySecret: cfg.AccessKeySecret,
		SecurityToken:   cfg.SecurityToken,
		Region:          cfg.Region,
		AuthVersion:     cfg.AuthVersion,
	})
	if err != nil {
		return nil, err
	}

	metaStore := blobStore
	if cfg.MetaBucket != cfg.BlobsBucket {
		metaStore, err = store.NewOSSStore(store.OSSConfig{
			Endpoint:        cfg.Endpoint,
			Bucket:          cfg.MetaBucket,
			AccessKeyID:     cfg.AccessKeyID,
			AccessKeySecret: cfg.AccessKeySecret,
			SecurityToken:   cfg.SecurityToken,
			Region:          cfg.Region,
			AuthVersion:     cfg.AuthVersion,
		})
		if err != nil {
			return nil, err
		}
	}

	return oci.NewService(blobStore, metaStore, cfg.Paths(), cfg.BlobURLTTL), nil
}

func NewRegistryHandler(cfg Config) (http.Handler, error) {
	service, err := NewService(cfg)
	if err != nil {
		return nil, err
	}

	if cfg.InternalEndpoint == "" {
		return registry.NewHandler(service), nil
	}

	internalCfg := cfg
	internalCfg.Endpoint = normalizeOSSEndpoint(cfg.InternalEndpoint, cfg.BlobsBucket)
	internalCfg.InternalEndpoint = ""
	internalService, err := NewService(internalCfg)
	if err != nil {
		return nil, err
	}
	return registry.NewHandlerWithInternal(service, internalService), nil
}

func normalizeOSSEndpoint(endpoint, bucket string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return ""
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}

	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" {
		return strings.TrimRight(endpoint, "/")
	}

	if bucket != "" {
		parsed.Host = strings.TrimPrefix(parsed.Host, bucket+".")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/")
}
