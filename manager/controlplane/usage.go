// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"errors"
	"net/http"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/usage"
)

// The query parameters of GetTenantUsage, as named in the answer to a request that
// cannot be answered.
const (
	fieldMeter = "meter"
	fieldDate  = "date"
)

// The values of Error.Error that only GetTenantUsage answers with.
const (
	codeUnknownMeter = "unknown_meter"
	codeFutureDate   = "future_date"
	codeExpiredDate  = "expired_date"
)

// GetTenantUsage returns the usage facts of the org of a tenant for a meter and a UTC
// day, which billing counts. Every service that may manage tenants may read them, of
// every tenant, whatever the org of its token.
//
// The status of the tenant is not looked at: a tenant that is suspended or cancelled was
// served on the days that are asked for, and gets its facts like an active one. Only an
// org that is not a tenant has none to give.
func (s *Server) GetTenantUsage(w http.ResponseWriter, r *http.Request, orgId OrgId, params GetTenantUsageParams) {
	id, ok := canonicalOrgId(orgId)
	if !ok {
		writeInvalid(w, invalid(fieldOrgId, "must be a UUID"))
		return
	}
	if !usage.IsMeter(params.Meter) {
		writeProblem(w, http.StatusBadRequest, codeUnknownMeter, fieldMeter, "must be a meter of the manifest")
		return
	}
	day, err := time.Parse(time.DateOnly, params.Date)
	if err != nil {
		writeInvalid(w, invalid(fieldDate, "must be a day, YYYY-MM-DD"))
		return
	}

	if s.Usage == nil || s.Tenants == nil {
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
		return
	}
	ctx := r.Context()
	tenant, err := s.Tenants.GetTenant(ctx, id)
	if err != nil {
		s.storeError(w, "get tenant", id, err)
		return
	}
	// a tenant that is being purged or is purged is answered like one that is not there
	if tenant == nil || tenant.Status.Purged() {
		writeError(w, http.StatusNotFound, codeTenantNotFound)
		return
	}

	report, err := s.Usage.Usage(ctx, id, params.Meter, day)
	switch {
	case errors.Is(err, usage.ErrUnknownMeter):
		writeProblem(w, http.StatusBadRequest, codeUnknownMeter, fieldMeter, "must be a meter of the manifest")
	case errors.Is(err, usage.ErrFutureDate):
		writeProblem(w, http.StatusBadRequest, codeFutureDate, fieldDate, "must not be after today (UTC)")
	case errors.Is(err, usage.ErrExpiredDate):
		writeProblem(w, http.StatusGone, codeExpiredDate, fieldDate, "is before the days that the manager keeps")
	case err != nil:
		s.readError(w, "read the usage", err)
	default:
		// the report is encoded as it is: the same facts are the same bytes
		writeJSON(w, http.StatusOK, report)
	}
}
