// SPDX-License-Identifier: Apache-2.0

package tenancy

// The permissions that a token of the platform can give to a caller of the manager.
const (
	PermStationRead      = "cpms.station.read"
	PermStationWrite     = "cpms.station.write"
	PermConnectorCommand = "cpms.connector.command"
	PermTariffWrite      = "cpms.tariff.write"
	PermSessionRead      = "cpms.session.read"
	PermTokenRead        = "cpms.token.read"  // #nosec G101 -- the name of a permission, not a credential
	PermTokenWrite       = "cpms.token.write" // #nosec G101 -- the name of a permission, not a credential
	// PermCdrWrite covers the corrections of the CDRs: taking a CDR back and charging
	// its session again. It is not PermTariffWrite: who sets the prices need not be who
	// corrects what was charged.
	PermCdrWrite = "cpms.cdr.write"
	// PermCertificateWrite covers the client certificates of an org that the gateway looks
	// up when a proxy in front of it terminates TLS: uploading and deleting them.
	PermCertificateWrite = "cpms.certificate.write"
	// PermPkiManage covers the station PKI of an org: uploading and deleting the CA
	// certificates that the client certificates of its charge stations may chain to.
	// Reading them needs PermStationRead only.
	PermPkiManage = "cpms.pki.manage"
	// PermTenantManage covers the control plane: creating, suspending and configuring
	// tenants.
	PermTenantManage = "cpms.tenant.manage"
	// PermOcpiConnection covers the legacy OCPI registration (POST /register).
	PermOcpiConnection = "ocpi.connection.manage"
	// PermRoamingRead and PermRoamingWrite cover the OCPI parties and connections of an
	// org (multi-party OCPI): reading them, and creating, registering, changing and
	// closing connections.
	PermRoamingRead  = "cpms.roaming.read"
	PermRoamingWrite = "cpms.roaming.write"
	// PermMessageLogReadSensitive covers unmasked token identifiers and other sensitive
	// fields in the OCPP message log.
	PermMessageLogReadSensitive = "cpms.message_log.read_sensitive"
)

// AllPermissions lists every permission that the manager knows.
var AllPermissions = []string{
	PermStationRead,
	PermStationWrite,
	PermConnectorCommand,
	PermTariffWrite,
	PermSessionRead,
	PermCdrWrite,
	PermTokenRead,
	PermTokenWrite,
	PermCertificateWrite,
	PermPkiManage,
	PermTenantManage,
	PermOcpiConnection,
	PermMessageLogReadSensitive,
	PermRoamingRead,
	PermRoamingWrite,
}

// WritePermissions are the permissions of the operations that create or change what a
// tenant owns. A suspended tenant cannot call an operation with one of them, unless the
// operation only reads. PermConnectorCommand is not one of them: commands to a charge
// station stay possible, because they can affect a driver on site. PermOcpiConnection
// is not either: what it covers does not belong to a tenant. PermCertificateWrite and
// PermPkiManage are not either, although the certificates of an org are its own:
// they decide whether its charge stations can connect, and a suspension never stops
// charging. A suspended tenant keeps uploading and deleting its CA certificates (one
// that expires must be replaced, one that is compromised must go) and revoking the
// certificates of its charge stations. PermRoamingWrite is not one either: roaming is
// charging, and the connections of a suspended tenant keep working; only a new
// connection is refused, by its operations themselves.
var WritePermissions = map[string]bool{
	PermStationWrite: true,
	PermTariffWrite:  true,
	PermCdrWrite:     true,
	PermTokenWrite:   true,
}

// ManifestPermissions lists the permissions that the platform can give to the callers of
// the API: every permission but PermTenantManage, which is only for the services of the
// platform that call the control plane.
var ManifestPermissions []string

func init() {
	for _, permission := range AllPermissions {
		if permission != PermTenantManage {
			ManifestPermissions = append(ManifestPermissions, permission)
		}
	}
}
