// SPDX-License-Identifier: Apache-2.0

package cpo

import (
	"net/http"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/ocpiurl"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
)

// getVersions answers GET /{party}/cpo/versions: the one version, 2.2.1.
func (s *Server) getVersions(w http.ResponseWriter, r *http.Request) {
	base := ocpiurl.BaseURL(s.deps.Config.PublicURLTemplate, TenantFrom(r.Context()), PartyFrom(r.Context()))
	v221.WriteData(w, s.now(), []v221.Version{{Version: v221.Version221, Url: ocpiurl.VersionURL(base)}})
}
