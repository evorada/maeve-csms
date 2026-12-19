// SPDX-License-Identifier: Apache-2.0

package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// cleanupTimeout is how long the service may take to put a file right after an
	// upload ended, also when the context of the upload itself is over.
	cleanupTimeout = 30 * time.Second
	// credentialAttempts is how often a new user name is drawn when one is taken.
	credentialAttempts = 4
)

// UploadTarget is where an operator sends the content of a file, and how.
type UploadTarget struct {
	// Method is the HTTP method of the request: "PUT".
	Method string
	URL    string
	// Headers are the headers that the request must carry as they are given here.
	Headers map[string]string
	// ExpiresAt is when the URL stops working.
	ExpiresAt time.Time
}

// NewFile describes the firmware image that an operator is about to upload.
type NewFile struct {
	// OrgId is the org that will own the file.
	OrgId    string
	FileName string
	// ContentType, SizeBytes and Sha256 (hex) are what the operator announces, when it
	// does: the content that arrives must have that size and that hash.
	ContentType *string
	SizeBytes   *int64
	Sha256      *string
	// Metadata is a JSON object that says more about the file, for example its version.
	Metadata  json.RawMessage
	CreatedBy *string
	Jti       *string
}

// DownloadOptions say for whom and how a download URL is made.
type DownloadOptions struct {
	// Protocol is https when empty.
	Protocol store.TransferProtocol
	// TTL is how long the URL works.
	TTL time.Duration
	// MaxLen is the most characters that the URL may have; 0 for no limit. A pre-signed
	// URL that is longer is replaced by the shorter URL of the endpoint of the manager.
	MaxLen int
	// ForOrgId is the org that will use the file: the org of the charge station that
	// downloads it, or of the operator. It must be allowed to use the file (UsableBy).
	ForOrgId string
	// StationKey and CommandId are recorded on the credential of an FTP download, which
	// belongs to that command.
	StationKey *string
	CommandId  *string
}

// Service is the file service that the HTTPS endpoints, the FTP ingress and the commands
// to the charge stations share. Make it with NewService.
//
// It never looks at the status of a tenant: a suspended tenant keeps its files, and its
// charge stations keep uploading and downloading.
type Service struct {
	Store   store.FileStore
	Objects ObjectStore
	// Tenants says which orgs are above an org, for the firmware that the orgs below its
	// owner may use.
	Tenants store.TenantStore
	Clock   clock.PassiveClock
	Config  Config
	// Uploads, when set, is told about each file that a charge station uploaded for a
	// command.
	Uploads UploadListener
}

// UploadListener is told about the files that the charge stations upload for commands.
type UploadListener interface {
	// OnStationUpload is told that the file that the command asked for is available. It
	// must not fail the upload: it logs its own errors.
	OnStationUpload(ctx context.Context, commandId, fileId string)
}

// NewService returns the file service. A configuration that Config.Validate refuses is an
// error.
func NewService(fileStore store.FileStore, objects ObjectStore, tenants store.TenantStore, clk clock.PassiveClock, cfg Config) (*Service, error) {
	switch {
	case fileStore == nil:
		return nil, errors.New("files: no file store")
	case objects == nil:
		return nil, errors.New("files: no object store")
	case tenants == nil:
		return nil, errors.New("files: no tenant store")
	case clk == nil:
		return nil, errors.New("files: no clock")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Service{Store: fileStore, Objects: objects, Tenants: tenants, Clock: clk, Config: cfg}, nil
}

// now is the time of the service as the store keeps it.
func (s *Service) now() time.Time {
	return store.FileTimestamp(s.Clock.Now())
}

// expiry returns when the retention deletes a file of a kind that became available at
// now: nil when the kind is kept until it is deleted by hand.
func expiry(rules kindRules, now time.Time) *time.Time {
	if rules.retention <= 0 {
		return nil
	}
	at := now.Add(rules.retention)
	return &at
}

// endpointURL returns the URL of the file endpoint of the manager for a purpose: the
// public base URL, /u/ or /d/, and a token for the file that expires at expires.
func (s *Service) endpointURL(fileId string, p Purpose, expires time.Time) (string, error) {
	token, err := SignToken(s.Config.SigningKey, fileId, p, expires)
	if err != nil {
		return "", err
	}
	return s.Config.PublicBaseURL + "/" + string(rune(p)) + "/" + token, nil
}

// ftpURL returns the URL of an FTP transfer with the credential in it. The user name and
// the password have no character that a URL would have to escape.
func (s *Service) ftpURL(protocol store.TransferProtocol, username, password, path string) string {
	u := url.URL{
		Scheme: string(protocol),
		User:   url.UserPassword(username, password),
		Host:   s.Config.FTPPublicHostName,
		Path:   "/" + path,
	}
	return u.String()
}

// newCredential revokes the unused credentials of the file for the purpose and the
// command, and stores a new one with a fresh user name and password. It returns the
// password, which is nowhere else: the store has its hash.
func (s *Service) newCredential(ctx context.Context, c store.FileCredential) (*store.FileCredential, string, error) {
	if _, err := s.Store.RevokeFileCredentials(ctx, c.FileId, c.Purpose, c.CommandId); err != nil {
		return nil, "", err
	}
	password, err := randomText(credentialPasswordAlphabet, credentialPasswordLength)
	if err != nil {
		return nil, "", err
	}
	hash := HashCredentialPassword(password)
	for attempt := 1; ; attempt++ {
		credential := c
		credential.SecretHash = &hash
		if credential.Username, err = newCredentialUsername(c.Purpose); err != nil {
			return nil, "", err
		}
		err = s.Store.CreateFileCredential(ctx, &credential)
		if err == nil {
			return &credential, password, nil
		}
		// a user name that is taken: draw another one
		if !errors.Is(err, store.ErrAlreadyExists) || attempt == credentialAttempts {
			return nil, "", err
		}
	}
}

// checkFTP reports whether an FTP URL can be handed out for the protocol.
func (s *Service) checkFTP(protocol store.TransferProtocol) error {
	if protocol != store.TransferProtocolFTP && protocol != store.TransferProtocolFTPS {
		return fmt.Errorf("%w: %q", ErrProtocolNotAvailable, protocol)
	}
	if s.Config.FTPPublicHostName == "" {
		return fmt.Errorf("%w: there is no FTP ingress", ErrProtocolNotAvailable)
	}
	return nil
}

// normalizedSha256 returns a SHA-256 in hex as the store keeps it: in lower case.
func normalizedSha256(sum string) (string, bool) {
	sum = strings.ToLower(sum)
	if raw, err := hex.DecodeString(sum); err != nil || len(raw) != sha256.Size {
		return "", false
	}
	return sum, true
}

// CreateFirmwareUpload creates the record of a firmware image that an operator is about to
// upload, and says where to send the content: with a PUT to a pre-signed URL of the object
// store, or to the endpoint of the manager, as the operator upload mode says (the
// endpoint also when the object store cannot pre-sign). The record is pending until the
// content has arrived and was checked (CompleteUpload, or ReceiveUpload at the endpoint),
// and is deleted by the retention when that does not happen in time.
//
// Who may create a file for the org is for the caller to decide. A file that cannot be
// created as described is ErrInvalidFile, one that is announced larger than firmware may
// be ErrFileTooLarge.
func (s *Service) CreateFirmwareUpload(ctx context.Context, in NewFile) (*store.FileRecord, UploadTarget, error) {
	const kind = store.FileKindFirmware
	rules, err := s.Config.rules(kind)
	if err != nil {
		return nil, UploadTarget{}, err
	}
	if !rules.operatorUpload {
		return nil, UploadTarget{}, fmt.Errorf("%w: an operator does not upload a file of the kind %s", ErrInvalidFile, kind)
	}
	if in.SizeBytes != nil {
		switch {
		case *in.SizeBytes < 1:
			return nil, UploadTarget{}, fmt.Errorf("%w: the size must be at least 1 byte", ErrInvalidFile)
		case *in.SizeBytes > rules.maxBytes:
			return nil, UploadTarget{}, fmt.Errorf("%w: %d bytes, and %s may have %d", ErrFileTooLarge, *in.SizeBytes, kind, rules.maxBytes)
		}
	}
	var sum *string
	if in.Sha256 != nil {
		normalized, ok := normalizedSha256(*in.Sha256)
		if !ok {
			return nil, UploadTarget{}, fmt.Errorf("%w: the SHA-256 is not 64 hex digits", ErrInvalidFile)
		}
		sum = &normalized
	}

	now := s.now()
	id, err := uuid.NewV7()
	if err != nil {
		return nil, UploadTarget{}, fmt.Errorf("create firmware upload: %w", err)
	}
	key, err := ObjectKey(s.Config.KeyPrefix, in.OrgId, kind, id.String(), in.FileName, now)
	if err != nil {
		return nil, UploadTarget{}, fmt.Errorf("%w: %w", ErrInvalidFile, err)
	}
	pendingUntil := now.Add(s.Config.Retention.Pending)
	f := &store.FileRecord{
		Id:          id.String(),
		OrgId:       in.OrgId,
		Kind:        kind,
		Status:      store.FileStatusPending,
		ObjectKey:   key,
		FileName:    in.FileName,
		ContentType: in.ContentType,
		SizeBytes:   in.SizeBytes,
		Sha256:      sum,
		Metadata:    in.Metadata,
		CreatedBy:   in.CreatedBy,
		Jti:         in.Jti,
		CreatedAt:   now,
		ExpiresAt:   &pendingUntil,
	}
	if err := s.Store.CreateFile(ctx, f); err != nil {
		var refused *store.FileError
		if errors.As(err, &refused) {
			return nil, UploadTarget{}, fmt.Errorf("%w: %w", ErrInvalidFile, err)
		}
		return nil, UploadTarget{}, fmt.Errorf("create firmware upload: %w", err)
	}

	target := UploadTarget{Method: http.MethodPut, ExpiresAt: now.Add(s.Config.OperatorURLTTL)}
	if s.Config.OperatorUploadMode == URLModePresigned {
		target.URL, target.Headers, err = s.Objects.PresignPut(ctx, key, s.Config.OperatorURLTTL)
		if err != nil && !errors.Is(err, ErrPresignNotSupported) {
			return nil, UploadTarget{}, fmt.Errorf("create firmware upload: %w", err)
		}
	}
	if target.URL == "" {
		if target.URL, err = s.endpointURL(f.Id, PurposeUpload, target.ExpiresAt); err != nil {
			return nil, UploadTarget{}, fmt.Errorf("create firmware upload: %w", err)
		}
		target.Headers = nil
	}
	return f, target, nil
}

// CompleteUpload makes a pending file available whose content was sent to the object
// store directly, with a pre-signed URL: it reads the object, checks that it is not
// larger than its kind may be and that it has the size and the SHA-256 that were
// announced, and records its size and its hash. Content that fails a check is deleted and
// the file is failed (ErrFileTooLarge, ErrEmptyUpload, ErrContentMismatch). When the
// content has not arrived the error wraps ErrObjectNotFound and the file stays pending.
//
// A file that is available already is returned as it is: completing is idempotent. A file
// that failed or was deleted is ErrUploadNotAccepted, a file that does not exist
// store.ErrNotFound. Who may complete a file is for the caller to decide (Manageable).
func (s *Service) CompleteUpload(ctx context.Context, fileId string) (*store.FileRecord, error) {
	f, err := s.Store.GetFile(ctx, fileId)
	if err != nil {
		return nil, fmt.Errorf("complete upload: %w", err)
	}
	switch f.Status {
	case store.FileStatusAvailable:
		return f, nil
	case store.FileStatusPending:
	default:
		return nil, fmt.Errorf("complete upload of file %s: %w: the file is %s", f.Id, ErrUploadNotAccepted, f.Status)
	}
	rules, err := s.Config.rules(f.Kind)
	if err != nil {
		return nil, err
	}

	info, err := s.Objects.Stat(ctx, f.ObjectKey)
	if err != nil {
		return nil, fmt.Errorf("complete upload of file %s: %w", f.Id, err)
	}
	if info.Size > rules.maxBytes {
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("complete upload of file %s: %w: %d bytes, and %s may have %d", f.Id, ErrFileTooLarge, info.Size, f.Kind, rules.maxBytes)
	}
	body, _, err := s.Objects.Get(ctx, f.ObjectKey, -1, -1)
	if err != nil {
		return nil, fmt.Errorf("complete upload of file %s: %w", f.Id, err)
	}
	counted := &countingHash{hash: sha256.New()}
	// one byte more than the kind may have shows an object that grew since it was looked at
	_, err = io.Copy(counted, io.LimitReader(body, rules.maxBytes+1))
	_ = body.Close()
	if err != nil {
		return nil, fmt.Errorf("complete upload of file %s: reading the object: %w", f.Id, err)
	}
	if err := s.checkContent(f, rules, counted); err != nil {
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("complete upload of file %s: %w", f.Id, err)
	}

	contentType := f.ContentType
	if contentType == nil && info.ContentType != "" && utf8.RuneCountInString(info.ContentType) <= store.MaxFileContentTypeLength {
		contentType = &info.ContentType
	}
	return s.makeAvailable(ctx, f, rules, counted, f.FileName, contentType)
}

// countingHash is the SHA-256 and the number of the bytes that were written to it.
type countingHash struct {
	hash hash.Hash
	n    int64
}

func (c *countingHash) Write(p []byte) (int, error) {
	n, err := c.hash.Write(p)
	c.n += int64(n)
	return n, err
}

func (c *countingHash) sum() string {
	return hex.EncodeToString(c.hash.Sum(nil))
}

// checkContent checks the content that arrived for a file against the rules of its kind
// and against what was announced for it.
func (s *Service) checkContent(f *store.FileRecord, rules kindRules, content *countingHash) error {
	switch {
	case content.n == 0:
		return ErrEmptyUpload
	case content.n > rules.maxBytes:
		return fmt.Errorf("%w: more than the %d bytes that %s may have", ErrFileTooLarge, rules.maxBytes, f.Kind)
	case f.SizeBytes != nil && *f.SizeBytes != content.n:
		return fmt.Errorf("%w: %d bytes were announced and %d came", ErrContentMismatch, *f.SizeBytes, content.n)
	case f.Sha256 != nil && *f.Sha256 != content.sum():
		return fmt.Errorf("%w: the SHA-256 is not the one that was announced", ErrContentMismatch)
	}
	return nil
}

// makeAvailable moves a pending file to available with what is known about its content.
// The store lets one caller move a pending file: when it was another one that made the
// file available, the file is returned as that caller left it (the content under its key
// is written once, so both saw the same); when the file was failed or deleted meanwhile,
// the content is deleted and the upload is not accepted.
func (s *Service) makeAvailable(ctx context.Context, f *store.FileRecord, rules kindRules, content *countingHash, fileName string, contentType *string) (*store.FileRecord, error) {
	now := s.now()
	sum := content.sum()
	available := *f
	available.Status = store.FileStatusAvailable
	available.FileName = fileName
	available.ContentType = contentType
	available.SizeBytes = &content.n
	available.Sha256 = &sum
	available.UploadedAt = &now
	available.ExpiresAt = expiry(rules, now)

	// the context of an upload may be over when its last byte has arrived
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	err := s.Store.UpdateFile(cleanupCtx, &available)
	if err == nil {
		return &available, nil
	}
	if !errors.Is(err, store.ErrInvalidState) {
		return nil, fmt.Errorf("file %s: %w", f.Id, err)
	}
	current, getErr := s.Store.GetFile(cleanupCtx, f.Id)
	if getErr != nil {
		return nil, fmt.Errorf("file %s: %w", f.Id, getErr)
	}
	if current.Status == store.FileStatusAvailable {
		return current, nil
	}
	// failed or deleted while the content arrived: nothing may stay under its key
	if delErr := s.Objects.Delete(cleanupCtx, f.ObjectKey); delErr != nil {
		return nil, fmt.Errorf("file %s: %w: the file is %s, and its content could not be deleted: %w", f.Id, ErrUploadNotAccepted, current.Status, delErr)
	}
	return nil, fmt.Errorf("file %s: %w: the file is %s", f.Id, ErrUploadNotAccepted, current.Status)
}

// failUpload marks a pending file failed and deletes what is under its key. It deletes
// only when it was the one that failed the file: a file that somebody else moved
// meanwhile keeps its content, which may be that of an upload that succeeded.
func (s *Service) failUpload(ctx context.Context, f *store.FileRecord) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	failed := *f
	failed.Status = store.FileStatusFailed
	if err := s.Store.UpdateFile(cleanupCtx, &failed); err != nil {
		return
	}
	// what cannot be deleted now is deleted by the retention, which retries
	_ = s.Objects.Delete(cleanupCtx, f.ObjectKey)
}

// CreateStationUpload creates the pending record of a file that a charge station of the
// org is asked to upload by a command (commandId, "" when there is none): diagnostics or
// a log. The file is named after the charge station, the kind and the time. It is deleted
// by the retention when the upload does not come in time. A kind that a charge station
// does not upload is ErrInvalidFile.
func (s *Service) CreateStationUpload(ctx context.Context, orgId, stationKey string, kind store.FileKind, commandId string) (*store.FileRecord, error) {
	rules, err := s.Config.rules(kind)
	if err != nil {
		return nil, err
	}
	if !rules.stationUpload {
		return nil, fmt.Errorf("%w: a charge station does not upload a file of the kind %s", ErrInvalidFile, kind)
	}
	if stationKey == "" {
		return nil, fmt.Errorf("%w: no charge station", ErrInvalidFile)
	}

	now := s.now()
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("create station upload: %w", err)
	}
	fileName := fmt.Sprintf("%s-%s-%s", stationKey, kind, now.UTC().Format("20060102T150405"))
	key, err := ObjectKey(s.Config.KeyPrefix, orgId, kind, id.String(), fileName, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFile, err)
	}
	pendingUntil := now.Add(s.Config.Retention.Pending)
	f := &store.FileRecord{
		Id:         id.String(),
		OrgId:      orgId,
		Kind:       kind,
		Status:     store.FileStatusPending,
		ObjectKey:  key,
		FileName:   fileName,
		StationKey: &stationKey,
		CreatedAt:  now,
		ExpiresAt:  &pendingUntil,
	}
	if commandId != "" {
		f.CommandId = &commandId
	}
	if err := s.Store.CreateFile(ctx, f); err != nil {
		var refused *store.FileError
		if errors.As(err, &refused) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidFile, err)
		}
		return nil, fmt.Errorf("create station upload: %w", err)
	}
	return f, nil
}

// StationUploadURL returns the URL to which a charge station uploads a pending file that
// CreateStationUpload made, valid for ttl, and records the protocol on the file (f is
// updated). For https it is the endpoint of the manager with a token. For ftp and ftps it
// carries a new credential for this file and its command. An FTP credential that was
// handed out for them before is revoked either way, so that of the FTP URLs the last one
// is the only one that works. (A token cannot be taken back; it ends with its lifetime,
// and a file takes one upload whichever URL brings it.) The pending file is kept at least
// as long as the URL is valid.
//
// The URL holds a secret (the token, the password): the caller gives it to the charge
// station and does not log it. A file that does not wait for an upload of a charge
// station is ErrUploadNotAccepted; FTP without an FTP ingress ErrProtocolNotAvailable.
func (s *Service) StationUploadURL(ctx context.Context, f *store.FileRecord, protocol store.TransferProtocol, ttl time.Duration) (string, error) {
	if f == nil {
		return "", errors.New("station upload URL: no file")
	}
	if err := checkLifetime(ttl); err != nil {
		return "", fmt.Errorf("station upload URL: %w", err)
	}
	if protocol != store.TransferProtocolHTTPS {
		if err := s.checkFTP(protocol); err != nil {
			return "", fmt.Errorf("station upload URL: %w", err)
		}
	}
	// what the store has decides, not what the caller holds
	current, err := s.Store.GetFile(ctx, f.Id)
	if err != nil {
		return "", fmt.Errorf("station upload URL: %w", err)
	}
	if current.Status != store.FileStatusPending || current.StationKey == nil {
		return "", fmt.Errorf("station upload URL for file %s: %w", current.Id, ErrUploadNotAccepted)
	}
	current.UploadProtocol = &protocol
	expires := s.now().Add(ttl)
	// the retention must not delete the file while the URL can still bring its content
	if current.ExpiresAt == nil || current.ExpiresAt.Before(expires) {
		current.ExpiresAt = &expires
	}
	if err := s.Store.UpdateFile(ctx, current); err != nil {
		if errors.Is(err, store.ErrInvalidState) {
			return "", fmt.Errorf("station upload URL for file %s: %w", current.Id, ErrUploadNotAccepted)
		}
		return "", fmt.Errorf("station upload URL: %w", err)
	}
	*f = *current

	if protocol == store.TransferProtocolHTTPS {
		// an FTP credential that was handed out for the upload before is of no use now
		if _, err := s.Store.RevokeFileCredentials(ctx, current.Id, store.FileCredentialUpload, current.CommandId); err != nil {
			return "", fmt.Errorf("station upload URL for file %s: %w", current.Id, err)
		}
		uploadURL, err := s.endpointURL(current.Id, PurposeUpload, expires)
		if err != nil {
			return "", fmt.Errorf("station upload URL: %w", err)
		}
		return uploadURL, nil
	}
	credential, password, err := s.newCredential(ctx, store.FileCredential{
		FileId:     current.Id,
		OrgId:      current.OrgId,
		StationKey: current.StationKey,
		CommandId:  current.CommandId,
		Purpose:    store.FileCredentialUpload,
		Protocol:   protocol,
		ExpiresAt:  expires,
	})
	if err != nil {
		return "", fmt.Errorf("station upload URL for file %s: %w", current.Id, err)
	}
	return s.ftpURL(protocol, credential.Username, password, ""), nil
}

// DownloadURL returns a URL with which the file can be downloaded for opts.TTL, for the
// org opts.ForOrgId. The file must be available and the org must be allowed to use it
// (UsableBy: the owner, or for firmware an org below the owner); otherwise the error is
// ErrFileNotUsable, whatever the reason.
//
// For https the URL is pre-signed by the object store when the download mode says so, and
// otherwise, or when the object store cannot pre-sign, or when the pre-signed URL is
// longer than opts.MaxLen, the endpoint of the manager with a token. For ftp and ftps,
// which only firmware is offered over, it carries a new credential for this file and
// opts.CommandId, acting for the org; a credential that was handed out for them before
// is revoked.
//
// The URL holds a secret (the signature, the token, the password): the caller hands it on
// and does not log it.
func (s *Service) DownloadURL(ctx context.Context, f *store.FileRecord, opts DownloadOptions) (string, error) {
	if f == nil {
		return "", errors.New("download URL: no file")
	}
	if err := checkLifetime(opts.TTL); err != nil {
		return "", fmt.Errorf("download URL: %w", err)
	}
	protocol := opts.Protocol
	if protocol == "" {
		protocol = store.TransferProtocolHTTPS
	}
	// what the store has decides, not what the caller holds
	current, err := s.Store.GetFile(ctx, f.Id)
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("download URL: %w", ErrFileNotUsable)
	}
	if err != nil {
		return "", fmt.Errorf("download URL: %w", err)
	}
	usable, err := UsableBy(ctx, s.Tenants, current, opts.ForOrgId)
	if errors.Is(err, ErrUnknownOrg) {
		// an org that is not known may not use the file: the same answer as for any other
		// org that may not
		return "", fmt.Errorf("download URL for file %s: %w: %w", current.Id, ErrFileNotUsable, err)
	}
	if err != nil {
		return "", fmt.Errorf("download URL for file %s: %w", current.Id, err)
	}
	if !usable || current.Status != store.FileStatusAvailable {
		return "", fmt.Errorf("download URL for file %s: %w", current.Id, ErrFileNotUsable)
	}
	rules, err := s.Config.rules(current.Kind)
	if err != nil {
		return "", err
	}
	expires := s.now().Add(opts.TTL)
	fits := func(u string) bool { return opts.MaxLen <= 0 || len(u) <= opts.MaxLen }

	if protocol == store.TransferProtocolHTTPS {
		if s.Config.DownloadMode == URLModePresigned {
			presigned, err := s.Objects.PresignGet(ctx, current.ObjectKey, opts.TTL)
			switch {
			case err == nil && fits(presigned):
				return presigned, nil
			case err != nil && !errors.Is(err, ErrPresignNotSupported):
				return "", fmt.Errorf("download URL for file %s: %w", current.Id, err)
			}
		}
		downloadURL, err := s.endpointURL(current.Id, PurposeDownload, expires)
		if err != nil {
			return "", fmt.Errorf("download URL for file %s: %w", current.Id, err)
		}
		if !fits(downloadURL) {
			return "", fmt.Errorf("download URL for file %s: %w: more than %d characters", current.Id, ErrURLTooLong, opts.MaxLen)
		}
		return downloadURL, nil
	}

	if err := s.checkFTP(protocol); err != nil {
		return "", fmt.Errorf("download URL for file %s: %w", current.Id, err)
	}
	if !rules.ftpDownload {
		return "", fmt.Errorf("download URL for file %s: %w: a file of the kind %s is not offered over FTP", current.Id, ErrProtocolNotAvailable, current.Kind)
	}
	// the length of the URL does not depend on the credential: no credential is made for
	// a URL that will not fit
	path := SafeName(current.FileName)
	if placeholder := s.ftpURL(protocol, strings.Repeat("u", credentialUsernameLength+1), strings.Repeat("p", credentialPasswordLength), path); !fits(placeholder) {
		return "", fmt.Errorf("download URL for file %s: %w: more than %d characters", current.Id, ErrURLTooLong, opts.MaxLen)
	}
	credential, password, err := s.newCredential(ctx, store.FileCredential{
		FileId:     current.Id,
		OrgId:      opts.ForOrgId,
		StationKey: opts.StationKey,
		CommandId:  opts.CommandId,
		Purpose:    store.FileCredentialDownload,
		Protocol:   protocol,
		ExpiresAt:  expires,
	})
	if err != nil {
		return "", fmt.Errorf("download URL for file %s: %w", current.Id, err)
	}
	return s.ftpURL(protocol, credential.Username, password, path), nil
}

// limitedReader reads up to limit bytes and fails with ErrFileTooLarge when there is more.
type limitedReader struct {
	r     io.Reader
	limit int64
	n     int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n > l.limit {
		return 0, ErrFileTooLarge
	}
	// one byte more than the limit tells a file of the limit from a larger one
	if room := l.limit + 1 - l.n; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.limit {
		return n, ErrFileTooLarge
	}
	return n, err
}

// uploadedName returns the name under which an upload arrived as the record of the file
// can keep it: the part after the last slash, or "" when there is nothing to keep.
func uploadedName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) || strings.ContainsRune(name, 0) ||
		utf8.RuneCountInString(name) > store.MaxFileNameLength {
		return ""
	}
	return name
}

// ReceiveUpload stores the content that r gives as the content of a pending file and makes
// the file available, with its size and its SHA-256, which it computes while the content
// passes through. The HTTPS endpoint and the FTP ingress both end here, after they have
// checked the token or the credential of the upload. contentType and stationFileName are
// what the sender said about the content, "" when it said nothing.
//
// A file takes one upload. A file that is not pending, and a file whose content is there
// already, is ErrUploadNotAccepted: nothing is changed then. Content that is larger than
// its kind may be (ErrFileTooLarge: the upload is cut off at the limit), that is empty
// (ErrEmptyUpload), that is not what was announced for the file (ErrContentMismatch) or
// that stops before its end fails the file: it is marked failed, and what arrived of it
// is deleted. A file that failed takes no second upload.
func (s *Service) ReceiveUpload(ctx context.Context, fileId string, r io.Reader, contentType, stationFileName string) (*store.FileRecord, error) {
	f, err := s.Store.GetFile(ctx, fileId)
	if err != nil {
		return nil, fmt.Errorf("receive upload: %w", err)
	}
	if f.Status != store.FileStatusPending {
		return nil, fmt.Errorf("receive upload for file %s: %w: the file is %s", f.Id, ErrUploadNotAccepted, f.Status)
	}
	rules, err := s.Config.rules(f.Kind)
	if err != nil {
		return nil, err
	}
	if contentType == "" && f.ContentType != nil {
		contentType = *f.ContentType
	}
	if utf8.RuneCountInString(contentType) > store.MaxFileContentTypeLength || !utf8.ValidString(contentType) || strings.ContainsRune(contentType, 0) {
		contentType = ""
	}

	counted := &countingHash{hash: sha256.New()}
	limited := &limitedReader{r: r, limit: rules.maxBytes}
	if _, err := s.Objects.Put(ctx, f.ObjectKey, io.TeeReader(limited, counted), -1, contentType); err != nil {
		if errors.Is(err, ErrObjectExists) {
			// the content of the file is there: another upload was faster, or the content
			// was sent to the object store directly and waits for CompleteUpload
			return nil, fmt.Errorf("receive upload for file %s: %w: the file has its content", f.Id, ErrUploadNotAccepted)
		}
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("receive upload for file %s: %w", f.Id, err)
	}
	if err := s.checkContent(f, rules, counted); err != nil {
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("receive upload for file %s: %w", f.Id, err)
	}

	fileName := f.FileName
	if name := uploadedName(stationFileName); name != "" {
		fileName = name
	}
	var storedType *string
	if contentType != "" {
		storedType = &contentType
	}
	available, err := s.makeAvailable(ctx, f, rules, counted, fileName, storedType)
	if err != nil {
		return nil, fmt.Errorf("receive upload: %w", err)
	}
	s.tellUpload(ctx, available)
	return available, nil
}

// tellUpload tells Uploads about a file that a charge station uploaded for a command, also
// when the upload itself is over: the file is there either way.
func (s *Service) tellUpload(ctx context.Context, f *store.FileRecord) {
	if s.Uploads == nil || f.CommandId == nil || f.StationKey == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("telling the command about an upload of a charge station panicked", "fileId", f.Id,
				"commandId", *f.CommandId, "panic", r)
		}
	}()
	s.Uploads.OnStationUpload(ctx, *f.CommandId, f.Id)
}

// ManagedFile describes a file that the manager makes itself.
type ManagedFile struct {
	OrgId string
	// Kind is a kind whose files the manager writes (the export of a tenant).
	Kind     store.FileKind
	FileName string
	// ContentType is what the content is, "" when it is not said.
	ContentType string
	Metadata    json.RawMessage
	// CreatedBy is who asked for the file, when somebody did.
	CreatedBy *string
}

// WriteManagedFile creates the record of a file that the manager makes itself, stores
// what write writes as its content, and makes the file available with its size, its
// SHA-256 (both are computed while the content passes through) and the expiry of its
// kind. The content goes from write to the object store as it is written and is never all
// in memory. write gets a context that ends when the content is not wanted any more.
//
// When write fails, when the object store does, when nothing was written or more than an
// object may hold, or when ctx ends, the file is marked failed, what was stored of it is
// deleted, and the error is returned: no part of a file stays. A panic of write is
// returned as an error. A kind that the manager does not write is ErrInvalidFile.
//
// The record is pending while the content is written and waits no longer than an upload
// may (the retention of pending files): content that takes longer than that is not
// accepted.
func (s *Service) WriteManagedFile(ctx context.Context, in ManagedFile, write func(ctx context.Context, w io.Writer) error) (*store.FileRecord, error) {
	rules, err := s.Config.rules(in.Kind)
	if err != nil {
		return nil, err
	}
	switch {
	case !rules.managerWritten:
		return nil, fmt.Errorf("%w: the manager does not write a file of the kind %s", ErrInvalidFile, in.Kind)
	case write == nil:
		return nil, fmt.Errorf("%w: nothing writes the content", ErrInvalidFile)
	case utf8.RuneCountInString(in.ContentType) > store.MaxFileContentTypeLength || !utf8.ValidString(in.ContentType) ||
		strings.ContainsRune(in.ContentType, 0):
		return nil, fmt.Errorf("%w: the content type cannot be kept", ErrInvalidFile)
	}

	now := s.now()
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("write file: %w", err)
	}
	key, err := ObjectKey(s.Config.KeyPrefix, in.OrgId, in.Kind, id.String(), in.FileName, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFile, err)
	}
	var contentType *string
	if in.ContentType != "" {
		contentType = &in.ContentType
	}
	pendingUntil := now.Add(s.Config.Retention.Pending)
	f := &store.FileRecord{
		Id:          id.String(),
		OrgId:       in.OrgId,
		Kind:        in.Kind,
		Status:      store.FileStatusPending,
		ObjectKey:   key,
		FileName:    in.FileName,
		ContentType: contentType,
		Metadata:    in.Metadata,
		CreatedBy:   in.CreatedBy,
		CreatedAt:   now,
		ExpiresAt:   &pendingUntil,
	}
	if err := s.Store.CreateFile(ctx, f); err != nil {
		var refused *store.FileError
		if errors.As(err, &refused) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidFile, err)
		}
		return nil, fmt.Errorf("write file: %w", err)
	}

	pr, pw := io.Pipe()
	writeCtx, stopWriting := context.WithCancel(ctx)
	defer stopWriting()
	written := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("the writer of the content panicked: %v", r)
			}
			// the end of the content for the object store, or why there is no end
			_ = pw.CloseWithError(err)
			written <- err
		}()
		err = write(writeCtx, pw)
	}()

	counted := &countingHash{hash: sha256.New()}
	limited := &limitedReader{r: pr, limit: rules.maxBytes}
	_, putErr := s.Objects.Put(ctx, f.ObjectKey, io.TeeReader(limited, counted), -1, in.ContentType)
	// an object store that gave up leaves the writer writing: its next write fails now
	if putErr != nil {
		_ = pr.CloseWithError(putErr)
	} else {
		_ = pr.Close()
	}
	stopWriting()
	writeErr := <-written

	switch {
	case writeErr != nil:
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("write file %s: %w", f.Id, writeErr)
	case putErr != nil:
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("write file %s: %w", f.Id, putErr)
	}
	if err := s.checkContent(f, rules, counted); err != nil {
		s.failUpload(ctx, f)
		return nil, fmt.Errorf("write file %s: %w", f.Id, err)
	}
	available, err := s.makeAvailable(ctx, f, rules, counted, f.FileName, contentType)
	if err != nil {
		return nil, fmt.Errorf("write file: %w", err)
	}
	return available, nil
}

// Delete deletes the content of a file and marks its record deleted. The record stays.
// Deleting a file that is deleted already does nothing; a file that does not exist is
// store.ErrNotFound. Who may delete a file is for the caller to decide (Manageable).
//
// The content goes first: when the record cannot be marked afterwards, the file is still
// listed and deleting it again finishes the work. An upload that is on its way while the
// file is deleted is not accepted, and what it stored is deleted too.
func (s *Service) Delete(ctx context.Context, fileId string) error {
	f, err := s.Store.GetFile(ctx, fileId)
	if err != nil {
		return fmt.Errorf("delete file: %w", err)
	}
	if f.Status == store.FileStatusDeleted {
		return nil
	}
	return s.deleteFile(ctx, f)
}

func (s *Service) deleteFile(ctx context.Context, f *store.FileRecord) error {
	if err := s.Objects.Delete(ctx, f.ObjectKey); err != nil {
		return fmt.Errorf("delete file %s: %w", f.Id, err)
	}
	now := s.now()
	deleted := *f
	deleted.Status = store.FileStatusDeleted
	deleted.DeletedAt = &now
	if err := s.Store.UpdateFile(ctx, &deleted); err != nil {
		return fmt.Errorf("delete file %s: %w", f.Id, err)
	}
	return nil
}
