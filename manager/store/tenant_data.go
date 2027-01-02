// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// TenantDataJobKind says what a job does with the data of a tenant.
type TenantDataJobKind string

const (
	// TenantDataJobExport makes a file with the data of the tenant.
	TenantDataJobExport TenantDataJobKind = "export"
	// TenantDataJobArchive writes the legal archive of a cancelled tenant.
	TenantDataJobArchive TenantDataJobKind = "archive"
	// TenantDataJobPurge deletes the data of a cancelled tenant whose legal archive is
	// complete.
	TenantDataJobPurge TenantDataJobKind = "purge"
)

// TenantDataJobKinds returns every kind of job that a store keeps.
func TenantDataJobKinds() []TenantDataJobKind {
	return []TenantDataJobKind{TenantDataJobExport, TenantDataJobArchive, TenantDataJobPurge}
}

// Valid reports whether k is a kind that a store keeps.
func (k TenantDataJobKind) Valid() bool {
	switch k {
	case TenantDataJobExport, TenantDataJobArchive, TenantDataJobPurge:
		return true
	}
	return false
}

// TenantDataJobStatus is where a job is: queued until a runner claims it, running while
// the runner works on it, and then succeeded or failed for good.
type TenantDataJobStatus string

const (
	TenantDataJobQueued    TenantDataJobStatus = "queued"
	TenantDataJobRunning   TenantDataJobStatus = "running"
	TenantDataJobSucceeded TenantDataJobStatus = "succeeded"
	TenantDataJobFailed    TenantDataJobStatus = "failed"
)

// Valid reports whether s is a status that a store keeps.
func (s TenantDataJobStatus) Valid() bool {
	switch s {
	case TenantDataJobQueued, TenantDataJobRunning, TenantDataJobSucceeded, TenantDataJobFailed:
		return true
	}
	return false
}

// Active reports whether a job with the status still has work to do. An org has one
// active job of a kind at most.
func (s TenantDataJobStatus) Active() bool {
	return s == TenantDataJobQueued || s == TenantDataJobRunning
}

const (
	// MaxTenantDataJobRequestedByLength is the most characters of who asked for a job.
	MaxTenantDataJobRequestedByLength = 255
	// MaxTenantDataJobParamsBytes is the most bytes of the parameters of a job.
	MaxTenantDataJobParamsBytes = 4096
	// MaxTenantDataJobErrorLength is the most characters of the error of a job.
	MaxTenantDataJobErrorLength = 1000
)

// TenantDataJob is one job on the data of a tenant. The times are kept to the microsecond
// (see TenantDataTimestamp).
type TenantDataJob struct {
	// Id is a UUID. CreateTenantDataJob makes one when it is empty.
	Id    string
	OrgId string
	Kind  TenantDataJobKind
	// Status is where the job is. A job is created queued.
	Status TenantDataJobStatus
	// Params is a JSON object with what was asked for, for an export {"unmasked": false}.
	// It never holds a secret.
	Params json.RawMessage
	// RequestedBy is the subject of the principal that asked for the job.
	RequestedBy string
	// FileId is the record of the file that the job made in the file store, ObjectKey the
	// place of its content, Sha256 and SizeBytes what was written. They are set when the
	// job succeeded. A URL to the file is never kept here.
	FileId    *string
	ObjectKey *string
	Sha256    *string
	SizeBytes *int64
	// Counts is the number of rows per dataset that the job handled.
	Counts map[string]int64
	// Error says why the job failed. It holds no secret and no data of the tenant.
	Error *string
	// Attempts is how often the job was claimed.
	Attempts int
	// CreatedAt is set by CreateTenantDataJob when it is zero.
	CreatedAt time.Time
	// StartedAt is when the job was claimed first, HeartbeatAt when the runner that has it
	// last said that it still works on it.
	StartedAt   *time.Time
	HeartbeatAt *time.Time
	CompletedAt *time.Time
}

// TenantDataTimestamp returns t as a store keeps the times of a job: UTC, to the
// microsecond.
func TenantDataTimestamp(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// CheckTenantDataJob says why a job cannot be created as it is, or nil. A store checks
// with it before it writes.
func CheckTenantDataJob(job *TenantDataJob) error {
	switch {
	case job == nil:
		return fmt.Errorf("tenant data job: no job")
	case uuid.Validate(job.OrgId) != nil:
		return fmt.Errorf("tenant data job: the org id is not a UUID")
	case job.Id != "" && uuid.Validate(job.Id) != nil:
		return fmt.Errorf("tenant data job: the id is not a UUID")
	case !job.Kind.Valid():
		return fmt.Errorf("tenant data job: unknown kind %q", job.Kind)
	case job.RequestedBy == "" || !utf8.ValidString(job.RequestedBy) || strings.ContainsRune(job.RequestedBy, 0) ||
		utf8.RuneCountInString(job.RequestedBy) > MaxTenantDataJobRequestedByLength:
		return fmt.Errorf("tenant data job: who asked for it must have 1 to %d characters", MaxTenantDataJobRequestedByLength)
	case len(job.Params) > MaxTenantDataJobParamsBytes:
		return fmt.Errorf("tenant data job: the parameters have more than %d bytes", MaxTenantDataJobParamsBytes)
	}
	if len(job.Params) > 0 {
		var params map[string]json.RawMessage
		if err := json.Unmarshal(job.Params, &params); err != nil || params == nil {
			return fmt.Errorf("tenant data job: the parameters are not a JSON object")
		}
	}
	return nil
}

// TenantDataJobStore keeps the jobs on the data of the tenants. A job that does not exist
// is ErrNotFound; a change that the state of the job does not allow is ErrInvalidState.
// Firestore returns ErrNotImplemented.
type TenantDataJobStore interface {
	// CreateTenantDataJob stores a new queued job and returns it with true. When the org
	// has a queued or running job of the same kind already, nothing is stored and that job
	// is returned with false: an org has one active job of a kind at most. The store does
	// not check that the org exists.
	CreateTenantDataJob(ctx context.Context, job *TenantDataJob) (*TenantDataJob, bool, error)
	// GetTenantDataJob returns the job of the org. A job of another org is ErrNotFound.
	GetTenantDataJob(ctx context.Context, orgId, jobId string) (*TenantDataJob, error)
	// LatestTenantDataJob returns the job of the org and the kind that was created last,
	// among those with the status when one is given.
	LatestTenantDataJob(ctx context.Context, orgId string, kind TenantDataJobKind, status *TenantDataJobStatus) (*TenantDataJob, error)
	// ClaimTenantDataJob gives the caller one job of the kinds to run: the oldest that is
	// queued, or that is running with a heartbeat older than staleAfter (its runner is
	// gone) and that was claimed fewer than maxAttempts times. The job is running then,
	// with now as its heartbeat and one attempt more. Two callers never get the same job.
	// ErrNotFound when there is nothing to claim.
	ClaimTenantDataJob(ctx context.Context, kinds []TenantDataJobKind, now time.Time, staleAfter time.Duration, maxAttempts int) (*TenantDataJob, error)
	// HeartbeatTenantDataJob says that the runner that claimed the job with this number of
	// attempts still works on it. ErrInvalidState when the job is not running or was
	// claimed again since: the runner then stops, the job is not its job any more.
	HeartbeatTenantDataJob(ctx context.Context, jobId string, attempt int, now time.Time) error
	// FinishTenantDataJob ends the running job job.Id as job.Status says (succeeded or
	// failed) and writes FileId, ObjectKey, Sha256, SizeBytes, Counts, Error and
	// CompletedAt of job. ErrInvalidState when the job is not running or was claimed again
	// since job.Attempts: nothing is written then.
	FinishTenantDataJob(ctx context.Context, job *TenantDataJob) error
	// FailStaleTenantDataJobs fails the running jobs of the kinds whose heartbeat is older
	// than staleAfter and that were claimed maxAttempts times or more, with reason as
	// their error, and returns them as they are then.
	FailStaleTenantDataJobs(ctx context.Context, kinds []TenantDataJobKind, now time.Time, staleAfter time.Duration, maxAttempts int, reason string) ([]*TenantDataJob, error)
}

var tenantDataSha256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CheckTenantDataJobResult says why a job cannot be finished as it is, or nil.
func CheckTenantDataJobResult(job *TenantDataJob) error {
	switch {
	case job == nil:
		return fmt.Errorf("tenant data job: no job")
	case job.Status != TenantDataJobSucceeded && job.Status != TenantDataJobFailed:
		return fmt.Errorf("tenant data job: a job ends succeeded or failed, not %q", job.Status)
	case job.Status == TenantDataJobFailed && (job.Error == nil || *job.Error == ""):
		return fmt.Errorf("tenant data job: a failed job has an error")
	case job.Error != nil && (!utf8.ValidString(*job.Error) || strings.ContainsRune(*job.Error, 0) ||
		utf8.RuneCountInString(*job.Error) > MaxTenantDataJobErrorLength):
		return fmt.Errorf("tenant data job: the error must have %d characters at most", MaxTenantDataJobErrorLength)
	case job.FileId != nil && uuid.Validate(*job.FileId) != nil:
		return fmt.Errorf("tenant data job: the file id is not a UUID")
	case job.Sha256 != nil && !tenantDataSha256.MatchString(*job.Sha256):
		return fmt.Errorf("tenant data job: the SHA-256 is not 64 lowercase hex digits")
	case job.SizeBytes != nil && *job.SizeBytes < 0:
		return fmt.Errorf("tenant data job: the size is negative")
	case job.CompletedAt == nil:
		return fmt.Errorf("tenant data job: a job that ended has the time when it ended")
	}
	for name, n := range job.Counts {
		if name == "" || n < 0 {
			return fmt.Errorf("tenant data job: the counts name a dataset and are not negative")
		}
	}
	return nil
}

// TenantDataset names one set of rows of a tenant: the rows of one table.
type TenantDataset string

// TenantDataOwner says how the rows of a table belong to an org.
type TenantDataOwner string

const (
	// TenantDataOwnerOrg is a table with a column org_id: a row belongs to that org,
	// whatever org the charge station or the token that it names belongs to now.
	TenantDataOwnerOrg TenantDataOwner = "org"
	// TenantDataOwnerStation is a table that has no org of its own and names a charge
	// station in charge_station_id: a row belongs to the org that the station is in now.
	TenantDataOwnerStation TenantDataOwner = "station"
	// TenantDataOwnerTransaction is a table whose rows name a transaction in
	// charge_station_id and transaction_id: a row belongs to the org of the transaction.
	TenantDataOwnerTransaction TenantDataOwner = "transaction"
	// TenantDataOwnerTariff is a table whose rows name a tariff in tariff_id: a row
	// belongs to the org of the tariff.
	TenantDataOwnerTariff TenantDataOwner = "tariff"
)

// TenantDataMask says how a column that can hold the identifier of a token is masked in
// an export that was not asked for unmasked.
type TenantDataMask string

const (
	// TenantDataMaskToken is a column whose value is the identifier of a token.
	TenantDataMaskToken TenantDataMask = "token"
	// TenantDataMaskOcpp is a column with an OCPP payload, which can name tokens in the
	// members that OCPP has for them, or with the progress of a command, which can also
	// hold the reports of a station on a customer (their data is masked whole).
	TenantDataMaskOcpp TenantDataMask = "ocpp"
	// TenantDataMaskCdrToken is a column with a token as a JSON object (the token of a CDR,
	// or an OCPI Token), whose members uid, contract_id, visual_number and group_id
	// identify the token.
	TenantDataMaskCdrToken TenantDataMask = "cdr_token"
	// TenantDataMaskOcpiObject is a column with an OCPI Session or CDR as a JSON object,
	// whose member cdr_token is a token that is masked as TenantDataMaskCdrToken masks one.
	TenantDataMaskOcpiObject TenantDataMask = "ocpi_object"
)

// TenantDataFilter says what a store takes out of the value of a column before the value
// leaves the store, in every export.
type TenantDataFilter string

const (
	// TenantDataFilterMembers keeps only the members of a JSON object that the column
	// names (TenantDataColumn.Members).
	TenantDataFilterMembers TenantDataFilter = "members"
	// TenantDataFilterSettings replaces the values of the settings of a charge station
	// whose names say that they are secrets (SecretSettingName).
	TenantDataFilterSettings TenantDataFilter = "settings"
	// TenantDataFilterRedact replaces the values of a JSON document at the paths that
	// another column of the row names (TenantDataColumn.PathsFrom): the secrets of the
	// payload of a command (Command.RedactPaths), which are in the stored payload until
	// the command is sent. It also replaces what TenantDataFilterOcppSecrets replaces.
	TenantDataFilterRedact TenantDataFilter = "redact"
	// TenantDataFilterOcppSecrets replaces the secrets that an OCPP payload is known to
	// carry, wherever they are in the document (see redactOcppSecrets): the location of a
	// file transfer, which can hold the credentials of a file server or a token of a
	// download, and the value of a setting whose name says that it is a secret. A command
	// that an operator made names no paths for them.
	TenantDataFilterOcppSecrets TenantDataFilter = "ocpp_secrets"
)

// TenantDataColumn is one column of a dataset that is exported.
type TenantDataColumn struct {
	Name string
	// Mask says that the column can hold the identifier of a token, and how. MaskWhen
	// narrows it to the rows in which the column MaskWhen.Column has the value
	// MaskWhen.Equals.
	Mask     TenantDataMask
	MaskWhen *TenantDataCondition
	// Filter says what is taken out of the value in every export, Members which members
	// TenantDataFilterMembers keeps and Dropped which members it is known to drop, with
	// the reason. PathsFrom is the exported column with the paths of TenantDataFilterRedact.
	Filter    TenantDataFilter
	Members   []string
	Dropped   map[string]string
	PathsFrom string
}

// TenantDataCondition is true for a row in which the column has the text value.
type TenantDataCondition struct {
	Column string
	Equals string
}

// TenantDatasetSpec says what a dataset is made of: the table, how its rows belong to an
// org, the columns that are exported in their order, and the columns that are never
// exported with the reason. Every column of the table is in one of the two lists.
type TenantDatasetSpec struct {
	Name  TenantDataset
	Table string
	Owner TenantDataOwner
	// Columns are exported, Omitted never.
	Columns []TenantDataColumn
	Omitted map[string]string
	// OrderBy are the columns that the rows are ordered by.
	OrderBy []string
}

// HasMasks reports whether the dataset has a column that is masked.
func (d *TenantDatasetSpec) HasMasks() bool {
	for _, c := range d.Columns {
		if c.Mask != "" {
			return true
		}
	}
	return false
}

// TenantDataRedactedValue replaces a secret in a value that is exported: the value of a
// setting of a charge station that is a secret, and a secret in the payload of a command.
const TenantDataRedactedValue = "***"

// SecretSettingName reports whether the name of a setting of a charge station says that
// its value is a secret: the password of the station (AuthorizationKey in OCPP 1.6,
// BasicAuthPassword in OCPP 2.0.1) and whatever else is named like a password or a key.
func SecretSettingName(name string) bool {
	lower := strings.ToLower(name)
	for _, part := range []string{"authorizationkey", "password", "passphrase", "secret", "privatekey", "psk"} {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

var jsonNull = json.RawMessage("null")

func isJSONNull(v json.RawMessage) bool {
	return len(v) == 0 || bytes.Equal(bytes.TrimSpace(v), jsonNull)
}

// redactJSONDocument returns the JSON document with the value at each of the paths, and
// every secret that an OCPP payload is known to carry (redactOcppSecrets), replaced by
// TenantDataRedactedValue. A path is a dot-separated list of object keys and array indexes
// ("value", "setVariableData.0.attributeValue"), as Command.RedactPaths has them; a path
// that the document does not have is left out. A document in which nothing is replaced is
// returned as it was. What is not a JSON document is replaced as a whole.
func redactJSONDocument(document json.RawMessage, paths []string) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	var doc any
	if err := decoder.Decode(&doc); err != nil {
		return json.Marshal(TenantDataRedactedValue)
	}
	changed := false
	for _, path := range paths {
		if redactJSONPath(doc, strings.Split(path, ".")) {
			changed = true
		}
	}
	if redactOcppSecrets(doc) {
		changed = true
	}
	if !changed {
		return document, nil
	}
	return json.Marshal(doc)
}

// redactJSONPath replaces the value at the path and reports whether there was one.
func redactJSONPath(doc any, path []string) bool {
	if len(path) == 0 {
		return false
	}
	key, rest := path[0], path[1:]
	switch node := doc.(type) {
	case map[string]any:
		value, found := node[key]
		switch {
		case !found:
		case len(rest) > 0:
			return redactJSONPath(value, rest)
		default:
			node[key] = TenantDataRedactedValue
			return true
		}
	case []any:
		index, err := strconv.Atoi(key)
		switch {
		case err != nil || index < 0 || index >= len(node):
		case len(rest) > 0:
			return redactJSONPath(node[index], rest)
		default:
			node[index] = TenantDataRedactedValue
			return true
		}
	}
	return false
}

// isFileLocationMember reports whether a member of an OCPP payload names where a charge
// station gets a file from or sends one to: location (UpdateFirmware, GetDiagnostics,
// PublishFirmware, and inside firmware) and remoteLocation (inside log, GetLog).
func isFileLocationMember(name string) bool {
	return strings.EqualFold(name, "location") || strings.EqualFold(name, "remoteLocation")
}

// redactOcppSecrets replaces, anywhere in the document, the secrets that an OCPP payload
// is known to carry, and reports whether it replaced one:
//
//   - the text of a member location or remoteLocation: the URL of a file transfer, which
//     can hold the user and the password of a file server, a signature or a token;
//   - the value of a setting whose name says that it is a secret (SecretSettingName):
//     the member value next to a member key (ChangeConfiguration and the answer to
//     GetConfiguration in OCPP 1.6), and the member attributeValue next to a variable
//     with such a name (SetVariables and the answer to GetVariables in OCPP 2.0.1).
func redactOcppSecrets(doc any) bool {
	changed := false
	switch node := doc.(type) {
	case map[string]any:
		for name, value := range node {
			if _, text := value.(string); text && isFileLocationMember(name) {
				if value != TenantDataRedactedValue {
					node[name] = TenantDataRedactedValue
					changed = true
				}
				continue
			}
			if redactOcppSecrets(value) {
				changed = true
			}
		}
		secret := func(member string) {
			if value, found := node[member]; found && value != nil && value != TenantDataRedactedValue {
				node[member] = TenantDataRedactedValue
				changed = true
			}
		}
		if key, text := node["key"].(string); text && SecretSettingName(key) {
			secret("value")
		}
		if variable, object := node["variable"].(map[string]any); object {
			if name, text := variable["name"].(string); text && SecretSettingName(name) {
				secret("attributeValue")
			}
		}
	case []any:
		for _, value := range node {
			if redactOcppSecrets(value) {
				changed = true
			}
		}
	}
	return changed
}

// filter takes out of the value of the column what never leaves the store; row are the
// values of the row. A value that is not what the filter expects is an error: nothing is
// exported unfiltered.
func (c *TenantDataColumn) filter(value json.RawMessage, row map[string]json.RawMessage) (json.RawMessage, error) {
	if c.Filter == "" || isJSONNull(value) {
		return value, nil
	}
	switch c.Filter {
	case TenantDataFilterRedact:
		var paths []string
		if from := row[c.PathsFrom]; !isJSONNull(from) {
			if err := json.Unmarshal(from, &paths); err != nil {
				return nil, fmt.Errorf("the column %s is not a list of paths", c.PathsFrom)
			}
		}
		return redactJSONDocument(value, paths)
	case TenantDataFilterOcppSecrets:
		return redactJSONDocument(value, nil)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(value, &object); err != nil || object == nil {
		return nil, fmt.Errorf("the column %s is not a JSON object", c.Name)
	}
	switch c.Filter {
	case TenantDataFilterMembers:
		kept := make(map[string]json.RawMessage, len(c.Members))
		for _, member := range c.Members {
			if v, found := object[member]; found {
				kept[member] = v
			}
		}
		object = kept
	case TenantDataFilterSettings:
		for name, setting := range object {
			if !SecretSettingName(name) {
				continue
			}
			var members map[string]json.RawMessage
			if err := json.Unmarshal(setting, &members); err != nil || members == nil {
				// a secret in a form that is not known is not exported at all
				delete(object, name)
				continue
			}
			redacted, err := json.Marshal(TenantDataRedactedValue)
			if err != nil {
				return nil, err
			}
			for member := range members {
				if strings.EqualFold(member, "value") {
					members[member] = redacted
				}
			}
			encoded, err := json.Marshal(members)
			if err != nil {
				return nil, err
			}
			object[name] = encoded
		}
	default:
		return nil, fmt.Errorf("the column %s has the unknown filter %q", c.Name, c.Filter)
	}
	return json.Marshal(object)
}

// EncodeRow returns the row of the dataset as one JSON object on one line, with exactly
// the columns of the dataset in their order: a column that values does not have is null,
// and a value that is not a column of the dataset is an error, so that nothing that the
// dataset does not name can leave a store. The filters of the columns are applied.
func (d *TenantDatasetSpec) EncodeRow(values map[string]json.RawMessage) (json.RawMessage, error) {
	if len(values) > len(d.Columns) {
		return nil, fmt.Errorf("dataset %s: a row has columns that the dataset does not export", d.Name)
	}
	var out bytes.Buffer
	out.WriteByte('{')
	used := 0
	for i := range d.Columns {
		c := &d.Columns[i]
		value, found := values[c.Name]
		if found {
			used++
		}
		if isJSONNull(value) {
			value = jsonNull
		} else {
			filtered, err := c.filter(value, values)
			if err != nil {
				return nil, fmt.Errorf("dataset %s: %w", d.Name, err)
			}
			value = filtered
		}
		if i > 0 {
			out.WriteByte(',')
		}
		name, err := json.Marshal(c.Name)
		if err != nil {
			return nil, err
		}
		out.Write(name)
		out.WriteByte(':')
		if err := json.Compact(&out, value); err != nil {
			return nil, fmt.Errorf("dataset %s: the column %s is not JSON", d.Name, c.Name)
		}
	}
	if used != len(values) {
		return nil, fmt.Errorf("dataset %s: a row has columns that the dataset does not export", d.Name)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// TenantDataStore reads the data of a tenant dataset by dataset, and deletes it for the
// purge of the tenant (TenantPurgeStore): nothing else here deletes. Firestore returns
// ErrNotImplemented.
type TenantDataStore interface {
	// ExportTenantDataset calls emit for every row of the dataset that belongs to the org,
	// in the order of the dataset, with the row as one JSON object that has exactly the
	// columns of the dataset (TenantDatasetSpec.EncodeRow), and returns how many rows
	// there were. The rows are read one after the other and never all held in memory. An
	// error of emit ends the export and is returned. Identifiers of tokens are not masked
	// here: that is for the caller, who knows whether the export is masked. A dataset that
	// is not in TenantDatasets is an error.
	ExportTenantDataset(ctx context.Context, orgId string, dataset TenantDataset, emit func(row json.RawMessage) error) (int64, error)

	// TenantArchiveStore reads what the legal archive of a tenant holds, in one snapshot.
	TenantArchiveStore

	// TenantPurgeStore deletes the data of a tenant that is being purged.
	TenantPurgeStore
}

func plain(names ...string) []TenantDataColumn {
	columns := make([]TenantDataColumn, len(names))
	for i, name := range names {
		columns[i] = TenantDataColumn{Name: name}
	}
	return columns
}

// masked marks the named columns of columns with the mask.
func masked(columns []TenantDataColumn, mask TenantDataMask, names ...string) []TenantDataColumn {
	for _, name := range names {
		found := false
		for i := range columns {
			if columns[i].Name == name {
				columns[i].Mask = mask
				found = true
			}
		}
		if !found {
			panic(fmt.Sprintf("store: no column %s to mask", name))
		}
	}
	return columns
}

// column returns the column of columns with the name, to set more on it.
func column(columns []TenantDataColumn, name string) *TenantDataColumn {
	for i := range columns {
		if columns[i].Name == name {
			return &columns[i]
		}
	}
	panic(fmt.Sprintf("store: no column %s", name))
}

// Why a column is left out of a dataset.
const (
	omitPasswordHash = "the hash of a password of the charge station" // #nosec G101 -- a reason, not a credential
	omitAccessToken  = "identifies the access token of the request that made the row; of no use outside"
	omitOcpiToken    = "an OCPI credentials token" // #nosec G101 -- a reason, not a credential
)

// TenantDatasets are the datasets of a tenant in the order in which they are exported:
// what other rows refer to comes first. Every table of the schema is here or in
// TenantDataExcludedTables; a test of the PostgreSQL store fails when a table or a column
// is in neither, and when a dataset names a column that the table does not have.
var TenantDatasets = buildTenantDatasets()

func buildTenantDatasets() []TenantDatasetSpec {
	tenant := plain("org_id", "parent_id", "path", "slug", "org_key", "parties", "entitlements_version", "entitlements",
		"config_version", "config", "status", "created_at", "updated_at")
	config := column(tenant, "config")
	config.Filter = TenantDataFilterMembers
	config.Members = []string{"version", "default_security_profile", "accepted_cert_org_names", "heartbeat_interval_s",
		"default_tariff_ref", "adhoc_emsp_parties", "onboarding_mode", "onboarding_open_sp1", "onboarding_max_pending",
		"onboarding_boot_interval_s", "emsp_max_reservation_s"}
	config.Dropped = map[string]string{
		"onboarding_password_sha256": "the hash of the password with which new charge stations of the org connect",
	}

	settings := plain("charge_station_id", "settings", "created_at", "updated_at")
	column(settings, "settings").Filter = TenantDataFilterSettings

	sessionRules := plain("id", "org_id", "scope", "scope_ref", "kind", "name", "params", "enabled", "version", "created_at", "updated_at")
	scopeRef := column(sessionRules, "scope_ref")
	scopeRef.Mask = TenantDataMaskToken
	scopeRef.MaskWhen = &TenantDataCondition{Column: "scope", Equals: string(SessionRuleScopeToken)}

	commands := masked(plain("id", "org_id", "station_key", "ocpp_version", "action", "payload", "status", "result",
		"error_code", "error_description", "progress", "progress_at", "actor", "created_at", "sent_at",
		"completed_at", "expires_at", "redact_paths", "request_id"), TenantDataMaskOcpp, "payload", "result", "progress")
	payload := column(commands, "payload")
	payload.Filter = TenantDataFilterRedact
	payload.PathsFrom = "redact_paths"
	// what the charge station answered can repeat a secret that it was asked about
	column(commands, "result").Filter = TenantDataFilterOcppSecrets
	column(commands, "progress").Filter = TenantDataFilterOcppSecrets

	return []TenantDatasetSpec{
		{Name: "tenant", Table: "tenants", Owner: TenantDataOwnerOrg, Columns: tenant, OrderBy: []string{"org_id"}},
		{Name: "tenant_hostnames", Table: "tenant_hostnames", Owner: TenantDataOwnerOrg,
			Columns: plain("hostname", "org_id"), OrderBy: []string{"hostname"}},
		{Name: "locations", Table: "asset_locations", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "party_ref", "ocpi_id", "name", "address", "city", "postal_code", "state", "country",
				"latitude", "longitude", "time_zone", "parking_type", "publish", "opening_times", "facilities",
				"charging_when_closed", "external_refs", "default_tariff_ref", "version", "created_at", "updated_at", "deleted_at"),
			OrderBy: []string{"id"}},
		{Name: "evses", Table: "asset_evses", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "location_id", "station_key", "ocpp_evse_id", "evse_id", "physical_reference",
				"status", "version", "created_at", "updated_at", "deleted_at"),
			OrderBy: []string{"id"}},
		{Name: "connectors", Table: "asset_connectors", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "evse_uid", "ocpp_connector_id", "ocpi_id", "standard", "format", "power_type",
				"max_voltage", "max_amperage", "max_electric_power", "tariff_ref", "adhoc_tariff_ref", "version",
				"created_at", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "stations", Table: "charge_stations", Owner: TenantDataOwnerOrg,
			Columns: plain("charge_station_id", "org_id", "security_profile", "invalid_username_allowed", "location_id",
				"display_name", "max_capacity_kw", "allow_any_token", "state", "state_changed_at", "state_reason",
				"onboarding", "shared_credentials", "ocpp16_security_extension", "created_at", "updated_at"),
			Omitted: map[string]string{
				"base64_sha256_password":         omitPasswordHash,
				"pending_base64_sha256_password": omitPasswordHash,
			},
			OrderBy: []string{"charge_station_id"}},
		{Name: "station_settings", Table: "charge_station_settings", Owner: TenantDataOwnerStation,
			Columns: settings, OrderBy: []string{"charge_station_id"}},
		{Name: "station_runtime", Table: "charge_station_runtime", Owner: TenantDataOwnerStation,
			Columns: plain("charge_station_id", "ocpp_version", "vendor", "model", "serial_number", "firmware_version", "iccid",
				"imsi", "meter_serial_number", "meter_type", "last_boot_at", "created_at", "updated_at"),
			OrderBy: []string{"charge_station_id"}},
		{Name: "station_status", Table: "charge_station_status", Owner: TenantDataOwnerStation,
			Columns: plain("charge_station_id", "connected", "last_heartbeat", "firmware_version", "model", "vendor",
				"serial_number", "last_connected_at", "last_disconnected_at", "last_seen_at", "connection_id", "updated_at"),
			OrderBy: []string{"charge_station_id"}},
		{Name: "connector_status", Table: "connector_status", Owner: TenantDataOwnerStation,
			Columns: plain("charge_station_id", "evse_id", "connector_id", "status", "error_code", "info", "timestamp",
				"vendor_error_code", "vendor_id", "current_transaction_id", "updated_at"),
			OrderBy: []string{"charge_station_id", "evse_id", "connector_id"}},
		// the events and the monitors belong to the org of their charge station: a transfer
		// of the charge station moves them
		{Name: "station_events", Table: "charge_station_event", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "charge_station_id", "timestamp", "event_type", "category", "tech_code", "tech_info",
				"event_data", "component_id", "variable_id", "cleared", "event_id", "trigger", "notification_type",
				"actual_value", "severity", "evse_id", "connector_id", "transaction_id", "variable_monitoring_id", "created_at"),
			OrderBy: []string{"id"}},
		{Name: "device_reports", Table: "device_report", Owner: TenantDataOwnerStation,
			Columns: plain("id", "charge_station_id", "request_id", "generated_at", "report_type", "report_data", "created_at"),
			OrderBy: []string{"id"}},
		{Name: "variable_monitoring", Table: "variable_monitoring", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "charge_station_id", "monitor_id", "component_name", "component_instance",
				"evse_id", "connector_id", "variable_name", "variable_instance", "monitor_type", "value", "severity",
				"transaction", "status", "source", "command_id", "created_at", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "token_groups", Table: "token_groups", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "name", "prefix_match", "override_tariff_ref", "version", "created_at", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "tokens", Table: "tokens", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("id", "org_id", "country_code", "party_id", "type", "uid", "contract_id", "visual_number",
				"issuer", "group_id", "token_group_id", "valid", "language_code", "cache_mode", "last_updated", "expires_at",
				"created_at", "updated_at"), TenantDataMaskToken, "uid", "contract_id", "visual_number", "group_id"),
			OrderBy: []string{"id"}},
		{Name: "tariffs", Table: "tariffs", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "party_ref", "ocpi_id", "name", "current_version", "deleted_at", "created_at", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "tariff_versions", Table: "tariff_versions", Owner: TenantDataOwnerTariff,
			Columns: plain("tariff_id", "version", "currency", "type", "tariff_alt_text", "tariff_alt_url", "min_price_excl_vat",
				"min_price_incl_vat", "max_price_excl_vat", "max_price_incl_vat", "start_date_time", "end_date_time",
				"elements", "energy_mix", "idle_detection", "created_at", "created_by"),
			OrderBy: []string{"tariff_id", "version"}},
		{Name: "transactions", Table: "transactions", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("id", "charge_station_id", "org_id", "token_uid", "token_type", "id_token_group",
				"token_group_id", "meter_start", "meter_stop", "start_timestamp", "stop_timestamp", "stopped_reason",
				"updated_seq_no", "offline", "last_cost", "evse_id", "connector_id", "energy_wh", "reservation_id",
				"tariff_id", "tariff_version", "tariff_source", "idle_started_at", "idle_s", "charging_s", "average_power_w",
				"analysed_at", "cost_currency", "cost_excl_vat", "cost_incl_vat", "cost_final", "cost_rated_at", "no_cdr",
				"remote_start_id", "charging_state", "last_seq_no", "created_at", "updated_at"),
				TenantDataMaskToken, "token_uid", "id_token_group"),
			OrderBy: []string{"charge_station_id", "id"}},
		{Name: "transaction_meter_values", Table: "transaction_meter_values", Owner: TenantDataOwnerTransaction,
			Columns: plain("id", "charge_station_id", "transaction_id", "timestamp", "sampled_values", "created_at"),
			OrderBy: []string{"id"}},
		{Name: "meter_values", Table: "meter_values", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "charge_station_id", "evse_id", "transaction_id", "timestamp", "sampled_values", "received_at"),
			OrderBy: []string{"id"}},
		{Name: "cdrs", Table: "cdrs", Owner: TenantDataOwnerOrg,
			Columns: masked(masked(plain("id", "org_id", "party_ref", "country_code", "party_id", "ocpi_id", "station_key",
				"transaction_id", "revision", "financial_type", "credit_reference_id", "start_date_time", "end_date_time",
				"auth_method", "authorization_reference", "token", "token_uid", "contract_id", "emsp_country_code",
				"emsp_party_id", "location", "location_id", "evse_uid", "connector_uid", "meter_id", "meter_start_wh",
				"meter_stop_wh", "currency", "tariff_id", "tariff_version", "tariff_source", "tariff", "charging_periods",
				"price_breakdown", "rating_input", "total_energy_wh", "total_time_s", "total_charging_s", "total_parking_s",
				"total_cost_excl_vat", "total_cost_incl_vat", "total_fixed_cost_excl_vat", "total_fixed_cost_incl_vat",
				"total_energy_cost_excl_vat", "total_energy_cost_incl_vat", "total_time_cost_excl_vat",
				"total_time_cost_incl_vat", "total_parking_cost_excl_vat", "total_parking_cost_incl_vat", "unpriced",
				"remark", "correction", "created_at"), TenantDataMaskToken, "token_uid", "contract_id"),
				TenantDataMaskCdrToken, "token"),
			OrderBy: []string{"id"}},
		{Name: "reservations", Table: "reservations", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("reservation_id", "charge_station_id", "org_id", "connector_id", "id_tag", "parent_id_tag",
				"expiry_date", "status", "created_at"), TenantDataMaskToken, "id_tag", "parent_id_tag"),
			OrderBy: []string{"charge_station_id", "reservation_id"}},
		{Name: "charging_profiles", Table: "charging_profiles", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "charge_station_id", "connector_id", "charging_profile_id", "transaction_id",
				"stack_level", "charging_profile_purpose", "charging_profile_kind", "recurrency_kind", "valid_from",
				"valid_to", "charging_rate_unit", "duration", "start_schedule", "min_charging_rate",
				"charging_schedule_periods", "created_at", "updated_at", "ocpp201_transaction_id"),
			OrderBy: []string{"id"}},
		{Name: "local_auth_list", Table: "local_auth_list_entries", Owner: TenantDataOwnerStation,
			Columns: masked(plain("charge_station_id", "id_tag", "status", "expiry_date", "parent_id_tag", "created_at",
				"updated_at"), TenantDataMaskToken, "id_tag", "parent_id_tag"),
			OrderBy: []string{"charge_station_id", "id_tag"}},
		{Name: "local_auth_list_versions", Table: "local_auth_list_versions", Owner: TenantDataOwnerStation,
			Columns: plain("charge_station_id", "version", "updated_at"), OrderBy: []string{"charge_station_id"}},
		// the display messages belong to the org of their charge station: a transfer of
		// the charge station moves them
		{Name: "display_messages", Table: "display_messages", Owner: TenantDataOwnerOrg,
			Columns: plain("org_id", "charge_station_id", "message_id", "priority", "state", "start_date_time", "end_date_time",
				"transaction_id", "content", "language", "format", "display", "sync_status", "sync_error", "command_id",
				"source", "missing_on_station", "reported_request_id", "created_at", "updated_at"),
			OrderBy: []string{"charge_station_id", "message_id"}},
		{Name: "session_rules", Table: "session_rules", Owner: TenantDataOwnerOrg, Columns: sessionRules, OrderBy: []string{"id"}},
		{Name: "session_rule_events", Table: "session_rule_events", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("id", "org_id", "rule_id", "kind", "stage", "dry_run", "station_key", "connector_id",
				"transaction_id", "token_uid", "details", "command_id", "created_at"), TenantDataMaskToken, "token_uid"),
			Omitted: map[string]string{
				"dedupe_key": "the key that keeps a rule from firing twice; it can hold the identifier of a token and is of no use outside",
			},
			OrderBy: []string{"id"}},
		{Name: "commands", Table: "commands", Owner: TenantDataOwnerOrg,
			Columns: commands,
			Omitted: map[string]string{"jti": omitAccessToken},
			OrderBy: []string{"id"}},
		{Name: "status_history", Table: "connector_status_history", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "station_key", "evse_id", "connector_id", "kind", "status", "error_code", "info",
				"vendor_id", "vendor_error_code", "station_timestamp", "effective_at", "recorded_at"),
			OrderBy: []string{"id"}},
		{Name: "presence", Table: "connector_presence_days", Owner: TenantDataOwnerOrg,
			Columns: plain("org_id", "station_key", "evse_id", "connector_id", "subject_key", "day", "first_seen", "last_seen"),
			OrderBy: []string{"station_key", "evse_id", "connector_id", "day"}},
		// a WriteOnly attribute, such as the password of the charge station, is stored
		// without its value
		{Name: "device_model_variables", Table: "device_model_variables", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "station_key", "component_name", "component_instance", "evse_id", "connector_id",
				"variable_name", "variable_instance", "attribute_type", "value", "mutability", "persistent", "constant",
				"data_type", "unit", "min_limit", "max_limit", "values_list", "supports_monitoring", "source",
				"report_request_id", "value_status", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "device_model_report_requests", Table: "device_model_report_requests", Owner: TenantDataOwnerOrg,
			Columns: plain("org_id", "station_key", "request_id", "kind", "report_base", "status", "command_id", "requested_at",
				"generated_at", "last_seq_no", "frames", "completed_at"),
			OrderBy: []string{"station_key", "request_id"}},
		{Name: "trust_anchors", Table: "tenant_trust_anchors", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "kind", "label", "certificate_pem", "fingerprint_sha256", "subject", "not_before",
				"not_after", "issuing_ca_id", "chain_pem", "generation", "signing", "revoked_at", "revocation_reason",
				"created_at"),
			Omitted: map[string]string{
				"key_ref": "names the private key of the CA of the org in the secret store",
			},
			OrderBy: []string{"id"}},
		{Name: "station_certificates", Table: "issued_station_certificates", Owner: TenantDataOwnerOrg,
			Columns: plain("org_id", "serial_number", "issuer_fingerprint_sha256", "station_key", "fingerprint_sha256",
				"not_before", "not_after", "revoked_at", "revocation_reason", "revoked_by", "created_at"),
			OrderBy: []string{"serial_number"}},
		{Name: "files", Table: "files", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "kind", "status", "file_name", "content_type", "size_bytes", "sha256", "metadata",
				"station_key", "command_id", "upload_protocol", "created_by", "created_at", "uploaded_at", "expires_at",
				"deleted_at"),
			Omitted: map[string]string{
				"object_key": "the place of the content in the object store; of no use outside",
				"jti":        omitAccessToken,
			},
			OrderBy: []string{"id"}},
		// the multi-party OCPI role: the parties of the org and their connections to peers,
		// without the tokens
		{Name: "ocpi_tenant_parties", Table: "ocpi_tenant_parties", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "role", "country_code", "party_id", "internal", "name", "website", "logo_url",
				"status", "created_at", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "ocpi_connections", Table: "ocpi_connections", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "party_ref", "name", "kind", "purpose", "status", "initiated_by", "version",
				"peer_versions_url", "peer_version_url", "peer_roles", "peer_endpoints", "disabled_modules", "last_error",
				"registered_at", "created_at", "updated_at"),
			Omitted: map[string]string{ // #nosec G101 -- reasons, not credentials
				"inbound_token_hash":          "the hash of the OCPI token that the peer calls with",
				"previous_inbound_token_hash": "the hash of the OCPI token that the peer called with before a rotation",
				"outbound_token_key_id":       "names the key that seals the OCPI token that the platform calls the peer with",
				"outbound_token_ciphertext":   "the sealed OCPI token that the platform calls the peer with",
			},
			OrderBy: []string{"id"}},
		// the sessions and CDRs of the roaming tokens, with the authorizations of the eMSPs:
		// the tokens in them are masked like the tokens of the CDRs
		{Name: "ocpi_authorizations", Table: "ocpi_authorizations", Owner: TenantDataOwnerOrg,
			Columns: masked(masked(plain("id", "org_id", "party_ref", "connection_id", "auth_method",
				"authorization_reference", "token", "token_uid", "emsp_country_code", "emsp_party_id", "station_key",
				"location_id", "evse_uid", "connector_id", "expires_at", "consumed_by_session", "created_at"),
				TenantDataMaskToken, "token_uid"), TenantDataMaskCdrToken, "token"),
			OrderBy: []string{"id"}},
		{Name: "ocpi_tokens", Table: "ocpi_tokens", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("org_id", "party_ref", "connection_id", "country_code", "party_id", "uid", "type",
				"contract_id", "visual_number", "issuer", "group_id", "valid", "whitelist", "language",
				"default_profile_type", "energy_contract", "last_updated", "created_at", "updated_at"),
				TenantDataMaskToken, "uid", "contract_id", "visual_number", "group_id"),
			OrderBy: []string{"party_ref", "country_code", "party_id", "uid", "type"}},
		{Name: "ocpi_commands", Table: "ocpi_commands", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "party_ref", "connection_id", "emsp_country_code", "emsp_party_id", "command",
				"station_key", "ocpp_reservation_id", "deadline_at", "result", "result_message", "delivered_at", "created_at",
				"updated_at"),
			Omitted: map[string]string{"response_url": "the URL that the eMSP gave for the result: it can hold a secret of the eMSP"},
			OrderBy: []string{"id"}},
		{Name: "ocpi_reservations", Table: "ocpi_reservations", Owner: TenantDataOwnerOrg,
			Columns: plain("ocpp_reservation_id", "org_id", "party_ref", "connection_id", "emsp_country_code", "emsp_party_id",
				"reservation_id", "station_key", "evse_uid", "expiry_date", "created_at", "updated_at"),
			OrderBy: []string{"ocpp_reservation_id"}},
		{Name: "ocpi_sessions", Table: "ocpi_sessions", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("id", "org_id", "party_ref", "connection_id", "emsp_country_code", "emsp_party_id",
				"station_key", "transaction_id", "authorization_id", "status", "data", "last_updated", "last_pushed_at",
				"created_at"), TenantDataMaskOcpiObject, "data"),
			OrderBy: []string{"id"}},
		{Name: "ocpi_cdrs", Table: "ocpi_cdrs", Owner: TenantDataOwnerOrg,
			Columns: masked(plain("id", "org_id", "party_ref", "connection_id", "emsp_country_code", "emsp_party_id",
				"session_id", "credit", "data", "last_updated", "delivered_at", "peer_location_url", "created_at"),
				TenantDataMaskOcpiObject, "data"),
			OrderBy: []string{"id"}},
		{Name: "ocpi_locations", Table: "locations", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "country_code", "party_id", "location_data", "created_at", "updated_at"),
			OrderBy: []string{"id"}},
		{Name: "ocpi_parties", Table: "ocpi_parties", Owner: TenantDataOwnerOrg,
			Columns: plain("id", "org_id", "role", "country_code", "party_id", "url", "created_at", "updated_at"),
			Omitted: map[string]string{"token": omitOcpiToken},
			OrderBy: []string{"id"}},
		{Name: "ocpi_registrations", Table: "ocpi_registrations", Owner: TenantDataOwnerOrg,
			Columns: plain("org_id", "status", "created_at", "updated_at"),
			Omitted: map[string]string{"token": omitOcpiToken},
			OrderBy: []string{"created_at"}},
	}
}

const (
	excludeStationRequest = "a request that waits to be sent to a charge station, or its answer: short-lived working state"
	excludeFileTransfer   = "a file transfer that a charge station was asked for: its location can hold the credentials of a file server"
	excludePlatform       = "belongs to the platform, not to one org"
)

// TenantDataExcludedTables are the tables of the schema that are in no dataset, with the
// reason. A table that holds data of a tenant and is not exported still has to be
// emptied when the data of the tenant is deleted.
var TenantDataExcludedTables = map[string]string{
	"ocpp_message_log": "the message log is not part of an export: it is large, holds the identifiers of tokens and is read through the API",
	"outbox_events":    "the queue of the events to the message bus, not data that a tenant gave or made",
	"file_credentials": "the user names and the password hashes of the file transfers of charge stations",
	"tenant_data_jobs": "the jobs that make the exports; they are read through the control plane",

	"certificates":         "the client certificates that the gateway looks up behind a proxy that terminates TLS: what the manager issued is exported as station_certificates",
	"platform_issuing_cas": excludePlatform,
	"schema_migrations":    excludePlatform,

	"charge_station_certificates":          excludeStationRequest,
	"charge_station_triggers":              excludeStationRequest,
	"charge_station_data_transfer":         excludeStationRequest,
	"charge_station_clear_cache":           excludeStationRequest,
	"charge_station_change_availability":   excludeStationRequest,
	"charge_station_certificate_queries":   excludeStationRequest,
	"charge_station_certificate_deletions": excludeStationRequest,
	"remote_start_transaction_requests":    excludeStationRequest,
	"remote_stop_transaction_requests":     excludeStationRequest,
	"reset_request":                        excludeStationRequest,
	"unlock_connector_request":             excludeStationRequest,

	"diagnostics_request":     excludeFileTransfer,
	"diagnostics_status":      excludeFileTransfer,
	"log_request":             excludeFileTransfer,
	"log_status":              excludeFileTransfer,
	"firmware_update_request": excludeFileTransfer,
	"firmware_update_status":  excludeFileTransfer,
	"publish_firmware_status": excludeFileTransfer,

	"ocpi_connection_modules": "the sync state of the OCPI modules of a connection: working state, read through the API",
	"ocpi_hub_parties":        "the parties that an OCPI hub lists: a copy of what the hub sends",
	"ocpi_push_queue":         "the OCPI pushes that wait to be sent: short-lived working state whose payloads can hold token uids",
	"ocpi_location_index":     "derived from the locations, which are exported",
}

// FindTenantDataset returns the dataset with the name.
func FindTenantDataset(name TenantDataset) (*TenantDatasetSpec, bool) {
	for i := range TenantDatasets {
		if TenantDatasets[i].Name == name {
			return &TenantDatasets[i], true
		}
	}
	return nil, false
}

var tenantDataIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// CheckTenantDatasets says what is wrong with the datasets as they are declared, or nil:
// names that are not plain identifiers (they become file names and parts of SQL), a
// dataset or a table that is declared twice, a column that is both exported and omitted,
// a mask or a filter that is not known. The stores rely on it.
func CheckTenantDatasets(datasets []TenantDatasetSpec, excluded map[string]string) error {
	names := map[TenantDataset]bool{}
	tables := map[string]bool{}
	for i := range datasets {
		d := &datasets[i]
		switch {
		case !tenantDataIdentifier.MatchString(string(d.Name)):
			return fmt.Errorf("dataset %q: the name is not an identifier", d.Name)
		case !tenantDataIdentifier.MatchString(d.Table):
			return fmt.Errorf("dataset %s: the table %q is not an identifier", d.Name, d.Table)
		case names[d.Name]:
			return fmt.Errorf("dataset %s is declared twice", d.Name)
		case tables[d.Table]:
			return fmt.Errorf("dataset %s: the table %s is in two datasets", d.Name, d.Table)
		case excluded[d.Table] != "":
			return fmt.Errorf("dataset %s: the table %s is excluded too", d.Name, d.Table)
		case len(d.Columns) == 0 || len(d.OrderBy) == 0:
			return fmt.Errorf("dataset %s: no columns or no order", d.Name)
		}
		switch d.Owner {
		case TenantDataOwnerOrg, TenantDataOwnerStation, TenantDataOwnerTransaction, TenantDataOwnerTariff:
		default:
			return fmt.Errorf("dataset %s: unknown owner %q", d.Name, d.Owner)
		}
		names[d.Name] = true
		tables[d.Table] = true

		columns := map[string]bool{}
		for _, c := range d.Columns {
			switch {
			case !tenantDataIdentifier.MatchString(c.Name):
				return fmt.Errorf("dataset %s: the column %q is not an identifier", d.Name, c.Name)
			case columns[c.Name]:
				return fmt.Errorf("dataset %s: the column %s is declared twice", d.Name, c.Name)
			case d.Omitted[c.Name] != "":
				return fmt.Errorf("dataset %s: the column %s is exported and omitted", d.Name, c.Name)
			}
			columns[c.Name] = true
			switch c.Mask {
			case "", TenantDataMaskToken, TenantDataMaskOcpp, TenantDataMaskCdrToken, TenantDataMaskOcpiObject:
			default:
				return fmt.Errorf("dataset %s: the column %s has the unknown mask %q", d.Name, c.Name, c.Mask)
			}
			switch c.Filter {
			case "", TenantDataFilterSettings, TenantDataFilterOcppSecrets:
			case TenantDataFilterRedact:
				if c.PathsFrom == "" {
					return fmt.Errorf("dataset %s: the column %s names no column with its paths", d.Name, c.Name)
				}
			case TenantDataFilterMembers:
				if len(c.Members) == 0 {
					return fmt.Errorf("dataset %s: the column %s keeps no members", d.Name, c.Name)
				}
				for _, member := range c.Members {
					if c.Dropped[member] != "" {
						return fmt.Errorf("dataset %s: the member %s of %s is kept and dropped", d.Name, member, c.Name)
					}
				}
			default:
				return fmt.Errorf("dataset %s: the column %s has the unknown filter %q", d.Name, c.Name, c.Filter)
			}
		}
		for _, c := range d.Columns {
			if c.MaskWhen != nil && (c.Mask == "" || !columns[c.MaskWhen.Column]) {
				return fmt.Errorf("dataset %s: the condition of the mask of %s names no exported column", d.Name, c.Name)
			}
			if c.PathsFrom != "" && (c.Filter != TenantDataFilterRedact || !columns[c.PathsFrom]) {
				return fmt.Errorf("dataset %s: the paths of %s name no exported column", d.Name, c.Name)
			}
		}
		for name, reason := range d.Omitted {
			if !tenantDataIdentifier.MatchString(name) || reason == "" {
				return fmt.Errorf("dataset %s: the omitted column %q needs a name and a reason", d.Name, name)
			}
		}
		for _, name := range d.OrderBy {
			if !columns[name] && d.Omitted[name] == "" {
				return fmt.Errorf("dataset %s: the order names the column %s that is not declared", d.Name, name)
			}
		}
	}
	for table, reason := range excluded {
		if !tenantDataIdentifier.MatchString(table) || reason == "" {
			return fmt.Errorf("the excluded table %q needs a name and a reason", table)
		}
	}
	return nil
}
