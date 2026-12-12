// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/exp/slog"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/pki"
	"github.com/thoughtworks/maeve-csms/manager/tenantdata"
)

// LegalArchiveConfig configures the legal archive: where the manager writes what has to be
// kept of a cancelled tenant (its CDRs with their sessions and tariff versions) when the
// control plane asks for it. The archive is a bucket of its own with an object lock, not
// the bucket of [files]: what is written there cannot be changed or deleted until its
// retention ends, by the manager least of all.
type LegalArchiveConfig struct {
	// Enabled turns the legal archive on. Off, an archive that is asked for is refused,
	// and the section is checked for its form only: nothing is read and nothing connects.
	Enabled bool `mapstructure:"enabled" toml:"enabled"`
	// Prefix starts the key of every object of an archive, e.g. "cpms/": empty, or path
	// segments that each end with a slash.
	Prefix string `mapstructure:"prefix" toml:"prefix"`
	// DefaultRetention is how long an archive is retained when the request names no date.
	DefaultRetention string               `mapstructure:"default_retention" toml:"default_retention"`
	S3               LegalArchiveS3Config `mapstructure:"s3" toml:"s3"`
}

// LegalArchiveS3Config says where the bucket of the legal archive is. The manager never
// creates the bucket and never changes how it is set up: it asks, each time an archive is
// written, whether the bucket has an object lock, a default retention with the mode
// GOVERNANCE and a default encryption.
type LegalArchiveS3Config struct {
	// Endpoint is the host and the port under which the manager reaches the object
	// store, without a scheme, and UseSSL whether it does so over TLS.
	Endpoint string `mapstructure:"endpoint" toml:"endpoint"`
	UseSSL   bool   `mapstructure:"use_ssl" toml:"use_ssl"`
	Region   string `mapstructure:"region" toml:"region"`
	Bucket   string `mapstructure:"bucket" toml:"bucket"`
	// PathStyle puts the bucket into the path of a URL, as MinIO expects it.
	PathStyle bool `mapstructure:"path_style" toml:"path_style"`
	// AccessKeyID and SecretAccessKey are the references to the access key of the writer
	// of the archive: a key that may write retained objects and may not delete them.
	AccessKeyID     string `mapstructure:"access_key_id" toml:"access_key_id"`
	SecretAccessKey string `mapstructure:"secret_access_key" toml:"secret_access_key"`
}

// legalArchiveSettings is [legal_archive] as it was read.
type legalArchiveSettings struct {
	prefix           string
	defaultRetention time.Duration
}

// legalArchiveBucketCheckTimeout is how long the check of the bucket may take when the
// manager starts. A variable, so that a test need not wait that long.
var legalArchiveBucketCheckTimeout = 15 * time.Second

// checkLegalArchiveReference checks the form of the reference of a key of [legal_archive]
// without reading the secret. The value of the key is never in the error: a secret that
// was written into the file by mistake does not get into a log that way.
func checkLegalArchiveReference(key, ref string, enabled bool, vault *pki.VaultClient) error {
	if ref == "" && !enabled {
		return nil
	}
	if !enabled {
		// the form only: whether Vault is configured matters when the section is used
		if err := files.CheckSecretReference(ref); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		return nil
	}
	return checkFilesSecretReference(key, ref, vault)
}

// parseLegalArchiveConfig checks [legal_archive]. The form of the section is checked
// whether the archive is on or not, so that what is wrong with it is said when the manager
// starts: the prefix, the retention, the endpoint and the references to the access key.
// Enabled, the endpoint, the bucket, the region and the references are required, and the
// bucket must not be the bucket of [files]. Nothing is read and nothing connects here. An
// error names the key in the TOML file.
func parseLegalArchiveConfig(cfg *LegalArchiveConfig, filesS3 *FilesS3Config, vault *pki.VaultClient) (legalArchiveSettings, error) {
	parsed := legalArchiveSettings{prefix: cfg.Prefix}
	if !files.ValidKeyPrefix(cfg.Prefix) {
		return parsed, fmt.Errorf(`legal_archive.prefix must be empty or path segments that each end with "/", e.g. "cpms/": %q`, cfg.Prefix)
	}
	var err error
	// an archive that is retained for no time at all is none
	if parsed.defaultRetention, err = parsePositiveDuration("legal_archive.default_retention", cfg.DefaultRetention, false); err != nil {
		return parsed, err
	}
	if parsed.defaultRetention > tenantdata.MaxArchiveDefaultRetention {
		return parsed, fmt.Errorf("legal_archive.default_retention must be %s (%d years) at most: %s",
			tenantdata.MaxArchiveDefaultRetention, tenantdata.MaxArchiveRetentionYears, cfg.DefaultRetention)
	}

	s3 := &cfg.S3
	if s3.Endpoint != "" || cfg.Enabled {
		if err := checkS3Endpoint("legal_archive.s3.endpoint", "legal_archive.s3.use_ssl", s3.Endpoint, "legal_archive.enabled"); err != nil {
			return parsed, err
		}
	}
	if cfg.Enabled {
		switch {
		case s3.Bucket == "":
			return parsed, errors.New("legal_archive.s3.bucket is required with legal_archive.enabled (the manager never creates the bucket: it needs an object lock, which a bucket gets when it is created)")
		case s3.Region == "":
			return parsed, errors.New(`legal_archive.s3.region is required with legal_archive.enabled (MinIO takes "us-east-1")`)
		}
	}
	if err := checkLegalArchiveReference("legal_archive.s3.access_key_id", s3.AccessKeyID, cfg.Enabled, vault); err != nil {
		return parsed, err
	}
	if err := checkLegalArchiveReference("legal_archive.s3.secret_access_key", s3.SecretAccessKey, cfg.Enabled, vault); err != nil {
		return parsed, err
	}
	if cfg.Enabled && filesS3 != nil && s3.Bucket == filesS3.Bucket &&
		(strings.EqualFold(s3.Endpoint, filesS3.Endpoint) || strings.EqualFold(s3.Endpoint, filesS3.PublicEndpoint)) {
		// the file store deletes what its retention says, and a bucket with a default
		// retention would lock every file of the file store
		return parsed, errors.New("legal_archive.s3.bucket must not be the bucket of the files (files.s3.endpoint or files.s3.public_endpoint, and files.s3.bucket): the legal archive needs a bucket of its own")
	}
	return parsed, nil
}

// buildLegalArchiveStore reads the access key of the legal archive and makes the client of
// its object store. It asks the object store nothing. It can be called again when a secret
// could not be read.
func buildLegalArchiveStore(ctx context.Context, cfg *LegalArchiveConfig, vault *pki.VaultClient) (files.ArchiveStore, error) {
	s3 := &cfg.S3
	accessKeyID, err := resolveFilesSecret(ctx, "legal_archive.s3.access_key_id", s3.AccessKeyID, vault)
	if err != nil {
		return nil, err
	}
	secretAccessKey, err := resolveFilesSecret(ctx, "legal_archive.s3.secret_access_key", s3.SecretAccessKey, vault)
	if err != nil {
		return nil, err
	}
	archive, err := files.NewMinioArchiveStore(files.ArchiveS3Config{
		Endpoint:  s3.Endpoint,
		UseSSL:    s3.UseSSL,
		Region:    s3.Region,
		Bucket:    s3.Bucket,
		PathStyle: s3.PathStyle,
	}, files.Credentials{AccessKeyID: accessKeyID, SecretAccessKey: secretAccessKey})
	if err != nil {
		return nil, fmt.Errorf("legal_archive.s3: %w", err)
	}
	return archive, nil
}

// getLegalArchive creates the provider of the store of the legal archive, or none when
// [legal_archive] is not enabled: no secret is read then and nothing connects. The section
// was checked by parseLegalArchiveConfig.
//
// Nothing here stops the manager: the legal archive is not needed to serve a charge
// station. A secret that cannot be read (Vault does not give it, a file is not there yet)
// leaves the manager without the store of the archive, and the provider tries again until
// it is made (files.ArchiveProvider.Run); an archive that is asked for meanwhile waits. A
// bucket that does not exist or is not set up as a legal archive needs it, and an object
// store that does not answer, are logged: the bucket is asked again each time an archive
// is written, and an archive fails while it is not right.
//
// With the Firestore storage there is no legal archive: it keeps no jobs.
func getLegalArchive(ctx context.Context, cfg *LegalArchiveConfig, storageType string, vault *pki.VaultClient) (*files.ArchiveProvider, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if storageType == "firestore" {
		slog.Warn("the legal archive is off although legal_archive.enabled is set: the firestore storage keeps no jobs for it")
		return nil, nil
	}

	build := func(ctx context.Context) (files.ArchiveStore, error) {
		return buildLegalArchiveStore(ctx, cfg, vault)
	}
	archive, err := build(ctx)
	if err != nil {
		slog.Error("the legal archive is not ready: its store could not be made. The manager starts without it and tries again; an archive that is asked for meanwhile waits",
			"err", err)
		return files.NewDeferredArchiveProvider(build, err)
	}

	s3 := &cfg.S3
	checkCtx, cancel := context.WithTimeout(ctx, legalArchiveBucketCheckTimeout)
	defer cancel()
	err = archive.CheckBucket(checkCtx)
	switch {
	case err == nil:
		slog.Info("the legal archive is on: its bucket has an object lock, a default GOVERNANCE retention and a default encryption",
			"endpoint", s3.Endpoint, "use_ssl", s3.UseSSL, "bucket", s3.Bucket, "prefix", cfg.Prefix, "default_retention", cfg.DefaultRetention)
	case errors.Is(err, files.ErrBucketNotCompliant):
		slog.Error("the bucket of the legal archive is not what a legal archive needs: every archive fails with archive_bucket_not_compliant until it is. The manager starts; the bucket is asked again each time an archive is written",
			"endpoint", s3.Endpoint, "bucket", s3.Bucket, "err", err)
	case errors.Is(err, files.ErrObjectStoreUnreachable):
		slog.Error("the object store of the legal archive cannot be reached: the manager starts, and archives fail until it can be; the bucket was not checked",
			"endpoint", s3.Endpoint, "bucket", s3.Bucket, "err", err)
	default:
		slog.Error("the object store of the legal archive did not say how its bucket is set up: the manager starts, and archives fail until it does",
			"endpoint", s3.Endpoint, "bucket", s3.Bucket, "err", err)
	}
	return files.NewArchiveProvider(archive)
}
