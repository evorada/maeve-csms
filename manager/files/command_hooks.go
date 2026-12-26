// SPDX-License-Identifier: Apache-2.0

package files

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport"
)

// The schemes of the references to files that the stored payload of a command holds where
// the charge station gets a URL. A reference becomes a URL only when the command is sent,
// and that URL is only in the message that goes to the charge station: it holds a secret
// (a token, a signature, an FTP password), which is never stored.
const (
	// FileScheme names a firmware image of the file store that a charge station
	// downloads: cpms-file://{fileId}, with ?protocol=https|ftp|ftps.
	FileScheme = "cpms-file"
	// UploadScheme names the file into which a charge station uploads:
	// cpms-upload://{fileId}. A caller asks for a new one with cpms-upload://new, with
	// ?protocol=https|ftp|ftps.
	UploadScheme = "cpms-upload"
	// newUploadHost is the host of the reference that asks for a new upload.
	newUploadHost = "new"
)

// The actions that move a file.
const (
	actionUpdateFirmware       = "UpdateFirmware"
	actionSignedUpdateFirmware = "SignedUpdateFirmware"
	actionGetDiagnostics       = "GetDiagnostics"
	actionGetLog               = "GetLog"
)

// maxOcppLocation is the most characters of the location of SignedUpdateFirmware and of
// GetLog in OCPP 1.6, and of UpdateFirmware and GetLog in OCPP 2.0.1 (string[0..512]).
const maxOcppLocation = 512

// transfer says where the payload of a command of an action names the file that the
// command moves.
type transfer struct {
	// location is the path of the URL in the payload
	location []string
	// upload is the kind of the file that the charge station uploads; "" for a
	// download of firmware
	upload store.FileKind
	// maxLen is the most characters of the URL; 0 for no limit
	maxLen int
	// retrieve is the path of the time from which the charge station downloads
	retrieve []string
}

// transfers are the transfers of the actions that move a file, by OCPP version.
var transfers = map[transport.OcppVersion]map[string]transfer{
	transport.OcppVersion16: {
		actionUpdateFirmware:       {location: []string{"location"}, retrieve: []string{"retrieveDate"}},
		actionSignedUpdateFirmware: {location: []string{"firmware", "location"}, maxLen: maxOcppLocation, retrieve: []string{"firmware", "retrieveDateTime"}},
		actionGetDiagnostics:       {location: []string{"location"}, upload: store.FileKindDiagnostics},
		actionGetLog:               {location: []string{"log", "remoteLocation"}, upload: store.FileKindLog, maxLen: maxOcppLocation},
	},
	transport.OcppVersion201: {
		actionUpdateFirmware: {location: []string{"firmware", "location"}, maxLen: maxOcppLocation, retrieve: []string{"firmware", "retrieveDateTime"}},
		actionGetLog:         {location: []string{"log", "remoteLocation"}, upload: store.FileKindLog, maxLen: maxOcppLocation},
	},
}

// transferOf returns the transfer of the command, and whether its action moves a file.
func transferOf(cmd *store.Command) (transfer, bool) {
	t, ok := transfers[transport.OcppVersion(cmd.OcppVersion)][cmd.Action]
	return t, ok
}

// referenceFields says where a reference is taken, for the errors.
const referenceFields = "the location of an OCPP 1.6 UpdateFirmware (location), SignedUpdateFirmware (firmware.location), GetDiagnostics (location) or GetLog (log.remoteLocation), and of an OCPP 2.0.1 UpdateFirmware (firmware.location) or GetLog (log.remoteLocation)"

// FileReference returns the reference to a firmware image for the payload of a command;
// protocol "" names none.
func FileReference(fileId string, protocol store.TransferProtocol) string {
	return reference(FileScheme, fileId, protocol)
}

// NewUploadReference returns the reference that asks for a new upload; protocol "" names
// none.
func NewUploadReference(protocol store.TransferProtocol) string {
	return reference(UploadScheme, newUploadHost, protocol)
}

func reference(scheme, host string, protocol store.TransferProtocol) string {
	ref := scheme + "://" + host
	if protocol != "" {
		ref += "?protocol=" + url.QueryEscape(string(protocol))
	}
	return ref
}

// isReference reports whether a text is meant as a reference to a file, well formed or
// not.
func isReference(s string) bool {
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, FileScheme+":") || strings.HasPrefix(lower, UploadScheme+":")
}

// HasReference reports whether a payload holds a reference to a file anywhere.
func HasReference(payload json.RawMessage) bool {
	paths, err := referencePaths(payload)
	return err == nil && len(paths) > 0
}

// referencePaths returns the dot-separated paths of the texts of a payload that are meant
// as references to files.
func referencePaths(payload json.RawMessage) ([]string, error) {
	var decoded any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, err
	}
	var paths []string
	var walk func(v any, path string)
	walk = func(v any, path string) {
		child := func(name string) string {
			if path == "" {
				return name
			}
			return path + "." + name
		}
		switch v := v.(type) {
		case string:
			if isReference(v) {
				paths = append(paths, path)
			}
		case map[string]any:
			for name, value := range v {
				walk(value, child(name))
			}
		case []any:
			for i, value := range v {
				walk(value, child(strconv.Itoa(i)))
			}
		}
	}
	walk(decoded, "")
	return paths, nil
}

// fileRef is a parsed reference.
type fileRef struct {
	upload bool
	// id is the id of the file, or newUploadHost
	id string
	// protocol is "" when the reference names none
	protocol store.TransferProtocol
}

// parseReference parses a reference: the scheme, a file id (or "new" for an upload) as
// the host, and nothing else but the parameter protocol.
func parseReference(s string) (fileRef, error) {
	u, err := url.Parse(s)
	if err != nil {
		return fileRef{}, fmt.Errorf("%w: %q is not a URI", ErrInvalidReference, s)
	}
	ref := fileRef{upload: u.Scheme == UploadScheme}
	if (u.Scheme != FileScheme && !ref.upload) || u.Opaque != "" || u.User != nil || u.Port() != "" ||
		u.Path != "" || u.Fragment != "" {
		return fileRef{}, fmt.Errorf("%w: %q must be %s://{fileId} or %s://new, with ?protocol=https|ftp|ftps", ErrInvalidReference, s, FileScheme, UploadScheme)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return fileRef{}, fmt.Errorf("%w: the query of %q", ErrInvalidReference, s)
	}
	for name, values := range query {
		if name != "protocol" || len(values) != 1 {
			return fileRef{}, fmt.Errorf("%w: %q takes the parameter protocol once and nothing else", ErrInvalidReference, s)
		}
		ref.protocol = store.TransferProtocol(values[0])
		if !ref.protocol.Valid() {
			return fileRef{}, fmt.Errorf("%w: the protocol of %q must be https, ftp or ftps", ErrInvalidReference, s)
		}
	}
	if ref.upload && u.Host == newUploadHost {
		ref.id = newUploadHost
		return ref, nil
	}
	id, err := uuid.Parse(u.Host)
	if err != nil || len(u.Host) != len(id.String()) {
		return fileRef{}, fmt.Errorf("%w: %q names no file id", ErrInvalidReference, s)
	}
	ref.id = id.String()
	return ref, nil
}

// object decodes a JSON object; nil when it is not one.
func object(raw json.RawMessage) map[string]json.RawMessage {
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil
	}
	return decoded
}

// valueAt returns the raw value at the path of a JSON object, nil when there is none.
func valueAt(payload json.RawMessage, path []string) json.RawMessage {
	for _, name := range path {
		payload = object(payload)[name]
	}
	return payload
}

// stringAt returns the text at the path of a JSON object, and whether there is one.
func stringAt(payload json.RawMessage, path []string) (string, bool) {
	var text string
	raw := valueAt(payload, path)
	if raw == nil || json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

// withStringAt returns the payload with the text at the path replaced.
func withStringAt(payload json.RawMessage, path []string, value string) (json.RawMessage, error) {
	decoded := object(payload)
	if decoded == nil {
		return nil, errors.New("the payload is not a JSON object")
	}
	var raw json.RawMessage
	var err error
	if len(path) > 1 {
		raw, err = withStringAt(decoded[path[0]], path[1:], value)
	} else {
		raw, err = marshal(value)
	}
	if err != nil {
		return nil, err
	}
	decoded[path[0]] = raw
	return marshal(decoded)
}

// marshal encodes v as JSON and leaves &, < and > as they are: a URL keeps its form.
func marshal(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// addLifetime returns a + b, MaxURLLifetime at most; a is MaxURLLifetime at most.
func addLifetime(a, b time.Duration) time.Duration {
	if b >= MaxURLLifetime-a {
		return MaxURLLifetime
	}
	return a + max(b, 0)
}

// retryTime returns how long the charge station may retry a transfer: retries times
// retryInterval (seconds) of the payload, MaxURLLifetime at most.
func retryTime(payload json.RawMessage) time.Duration {
	var retries, interval int64
	if json.Unmarshal(valueAt(payload, []string{"retries"}), &retries) != nil ||
		json.Unmarshal(valueAt(payload, []string{"retryInterval"}), &interval) != nil ||
		retries <= 0 || interval <= 0 {
		return 0
	}
	if float64(retries)*float64(interval) >= MaxURLLifetime.Seconds() {
		return MaxURLLifetime
	}
	return time.Duration(retries*interval) * time.Second
}

// commandProgress is the progress of a command that moves a file when it is queued, as
// commands.Progress has it.
type commandProgress struct {
	State    string                 `json:"state"`
	FileId   string                 `json:"fileId"`
	Protocol store.TransferProtocol `json:"protocol"`
}

// progressQueued is the state of the progress of a command that moves a file until its
// charge station reports on the transfer.
const progressQueued = "queued"

// UsableFirmware returns the firmware image that a command for a charge station of the org
// may name: it is available, and the org may use it (UsableBy: the owner of the image, or
// an org below it). Neither the org of the image nor the org of the charge station is
// being purged. Otherwise it is ErrFileNotUsable, whatever the reason. The status of a
// tenant (active, suspended, cancelled) is not looked at.
func (s *Service) UsableFirmware(ctx context.Context, fileId, orgId string) (*store.FileRecord, error) {
	f, err := s.Store.GetFile(ctx, fileId)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("firmware %s: %w", fileId, ErrFileNotUsable)
	}
	if err != nil {
		return nil, fmt.Errorf("firmware %s: %w", fileId, err)
	}
	if f.Kind != store.FileKindFirmware || f.Status != store.FileStatusAvailable {
		return nil, fmt.Errorf("firmware %s: %w", fileId, ErrFileNotUsable)
	}
	for _, org := range []string{f.OrgId, orgId} {
		if err := s.checkNotPurged(ctx, org); err != nil {
			return nil, fmt.Errorf("firmware %s: %w", fileId, err)
		}
	}
	usable, err := UsableBy(ctx, s.Tenants, f, orgId)
	if errors.Is(err, ErrUnknownOrg) || (err == nil && !usable) {
		return nil, fmt.Errorf("firmware %s: %w", fileId, ErrFileNotUsable)
	}
	if err != nil {
		return nil, fmt.Errorf("firmware %s: %w", fileId, err)
	}
	return f, nil
}

// checkNotPurged returns ErrFileNotUsable when the org is a tenant that is being purged or
// was purged: its files are going away.
func (s *Service) checkNotPurged(ctx context.Context, orgId string) error {
	tenant, err := s.Tenants.GetTenant(ctx, orgId)
	if err != nil {
		return fmt.Errorf("reading the tenant %s: %w", orgId, err)
	}
	if tenant != nil && tenant.Status.Purged() {
		return fmt.Errorf("%w: the org %s is being purged", ErrFileNotUsable, orgId)
	}
	return nil
}

// CommandHooks turn the references to files in the payloads of the commands that move a
// file (OCPP 1.6 UpdateFirmware, SignedUpdateFirmware, GetDiagnostics and GetLog, OCPP
// 2.0.1 UpdateFirmware and GetLog) into URLs:
// Preprocess checks them when a command is queued, Resolve makes the URL when it is sent.
// They take the file service from Files for each command and never keep it. The station
// of a command belongs to the org of the command.
//
// They are also what the command tracker sets the status of an uploaded file with
// (commands.FileStatusSink).
type CommandHooks struct {
	Files *Provider
}

// Preprocess checks the reference to a file in the payload of a command when it is queued
// (commands.Preprocessor). A command without one is left alone.
//
// cpms-file://{fileId} must name a firmware image that the org of the command may use
// (UsableFirmware). cpms-upload://new creates the pending file into which the charge
// station uploads, for the command. The reference is rewritten with the file id (and,
// for firmware, with the protocol), and the progress of the command becomes
// {"state":"queued","fileId":…,"protocol":…}. A transfer without a protocol takes the
// default protocol of its action; ftp and ftps need the FTP ingress
// (ErrProtocolNotAvailable).
//
// A reference anywhere else is ErrInvalidReference; while there is no file service it is
// ErrNotReady.
func (h *CommandHooks) Preprocess(ctx context.Context, cmd *store.Command) error {
	paths, err := referencePaths(cmd.Payload)
	if err != nil || len(paths) == 0 {
		// a payload that is not JSON is refused by the check of its schema
		return nil
	}
	t, ok := transferOf(cmd)
	if !ok || len(paths) != 1 || paths[0] != strings.Join(t.location, ".") {
		return fmt.Errorf("%w: a reference to a file is taken in %s only", ErrInvalidReference, referenceFields)
	}
	text, _ := stringAt(cmd.Payload, t.location)
	ref, err := parseReference(text)
	if err != nil {
		return err
	}
	if wantUpload := t.upload != ""; ref.upload != wantUpload {
		scheme := FileScheme
		if wantUpload {
			scheme = UploadScheme
		}
		return fmt.Errorf("%w: %s takes a %s:// reference", ErrInvalidReference, cmd.Action, scheme)
	}
	if ref.upload && ref.id != newUploadHost {
		return fmt.Errorf("%w: an upload is asked for with %s", ErrInvalidReference, NewUploadReference(""))
	}
	svc, err := h.Files.Service()
	if err != nil {
		return err
	}
	protocol := ref.protocol
	if protocol == "" {
		protocol = svc.Config.defaultProtocol(cmd.Action, ref.upload)
	}
	if protocol != store.TransferProtocolHTTPS {
		if err := svc.checkFTP(protocol); err != nil {
			return err
		}
	}

	var fileId, rewritten string
	if ref.upload {
		if err := svc.checkNotPurged(ctx, cmd.OrgId); err != nil {
			return err
		}
		f, err := svc.CreateStationUpload(ctx, cmd.OrgId, cmd.StationKey, t.upload, cmd.Id)
		if err != nil {
			return err
		}
		f.UploadProtocol = &protocol
		if err := svc.Store.UpdateFile(ctx, f); err != nil {
			return fmt.Errorf("recording the protocol of the upload %s: %w", f.Id, err)
		}
		fileId, rewritten = f.Id, UploadScheme+"://"+f.Id
	} else {
		f, err := svc.UsableFirmware(ctx, ref.id, cmd.OrgId)
		if err != nil {
			return err
		}
		fileId, rewritten = f.Id, FileReference(f.Id, protocol)
	}

	payload, err := withStringAt(cmd.Payload, t.location, rewritten)
	if err != nil {
		return err
	}
	progress, err := json.Marshal(commandProgress{State: progressQueued, FileId: fileId, Protocol: protocol})
	if err != nil {
		return err
	}
	at := cmd.CreatedAt
	cmd.Payload, cmd.Progress, cmd.ProgressAt = payload, progress, &at
	return nil
}

// Resolve returns the payload that is sent for a command, with the URL of its file where
// the stored payload has the reference (commands.PayloadResolver); a command without one
// is sent as it is. cmd is not changed.
//
// For firmware the image is checked again (UsableFirmware) and a download URL made for
// the org of the command, valid for the firmware URL lifetime after the retrieve time of
// the command. For an upload the pending file of the command gets its upload URL, valid
// for the upload URL lifetime plus the time that the retries of the charge station may
// take. A lifetime longer than MaxURLLifetime is cut to it. Each send makes a new FTP
// credential, and the one of the send before stops working.
func (h *CommandHooks) Resolve(ctx context.Context, cmd *store.Command) (json.RawMessage, error) {
	t, ok := transferOf(cmd)
	if !ok {
		return cmd.Payload, nil
	}
	text, ok := stringAt(cmd.Payload, t.location)
	if !ok || !isReference(text) {
		return cmd.Payload, nil
	}
	ref, err := parseReference(text)
	if err != nil {
		return nil, err
	}
	svc, err := h.Files.Service()
	if err != nil {
		return nil, err
	}
	stationKey, commandId := cmd.StationKey, cmd.Id

	var location string
	if !ref.upload {
		f, err := svc.UsableFirmware(ctx, ref.id, cmd.OrgId)
		if err != nil {
			return nil, err
		}
		ttl := commandURLTTL(svc.Config.FirmwareURLTTL)
		if retrieve, ok := stringAt(cmd.Payload, t.retrieve); ok {
			if at, err := time.Parse(time.RFC3339, retrieve); err == nil {
				ttl = addLifetime(ttl, at.Sub(svc.Clock.Now()))
			}
		}
		location, err = svc.DownloadURL(ctx, f, DownloadOptions{
			Protocol: ref.protocol, TTL: ttl, MaxLen: t.maxLen, ForOrgId: cmd.OrgId, StationKey: &stationKey, CommandId: &commandId,
		})
		if err != nil {
			return nil, err
		}
	} else {
		f, err := svc.Store.GetFile(ctx, ref.id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("upload %s: %w", ref.id, err)
		}
		if f == nil || f.Kind != t.upload || f.CommandId == nil || *f.CommandId != cmd.Id ||
			f.StationKey == nil || *f.StationKey != cmd.StationKey || f.OrgId != cmd.OrgId {
			return nil, fmt.Errorf("upload %s: %w: it is not the file of the command", ref.id, ErrFileNotUsable)
		}
		if err := svc.checkNotPurged(ctx, f.OrgId); err != nil {
			return nil, err
		}
		protocol := store.TransferProtocolHTTPS
		if f.UploadProtocol != nil {
			protocol = *f.UploadProtocol
		}
		ttl := addLifetime(commandURLTTL(svc.Config.UploadURLTTL), retryTime(cmd.Payload))
		location, err = svc.StationUploadURL(ctx, f, protocol, ttl)
		if err != nil {
			return nil, err
		}
		if t.maxLen > 0 && len(location) > t.maxLen {
			return nil, fmt.Errorf("upload %s: %w: more than %d characters", f.Id, ErrURLTooLong, t.maxLen)
		}
	}
	return withStringAt(cmd.Payload, t.location, location)
}

// EnsureAvailable reports whether the file that a charge station said it uploaded is
// there: it is available, or its content is in the object store while the upload that
// brings it ends (commands.FileStatusSink). A file that does not exist is not.
func (h *CommandHooks) EnsureAvailable(ctx context.Context, fileId string) (bool, error) {
	svc, err := h.Files.Service()
	if err != nil {
		return false, err
	}
	f, err := svc.Store.GetFile(ctx, fileId)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case f.Status == store.FileStatusAvailable:
		return true, nil
	case f.Status != store.FileStatusPending:
		return false, nil
	}
	_, err = svc.Objects.Stat(ctx, f.ObjectKey)
	if errors.Is(err, ErrObjectNotFound) {
		return false, nil
	}
	return err == nil, err
}

// MarkStationUploadFailed marks failed the pending file into which a charge station was to
// upload, and deletes what is under its key (commands.FileStatusSink). A file that is not
// pending is left alone: an upload that came is kept.
func (h *CommandHooks) MarkStationUploadFailed(ctx context.Context, fileId string) error {
	svc, err := h.Files.Service()
	if err != nil {
		return err
	}
	f, err := svc.Store.GetFile(ctx, fileId)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.Status == store.FileStatusPending && f.StationKey != nil {
		svc.failUpload(ctx, f)
	}
	return nil
}
