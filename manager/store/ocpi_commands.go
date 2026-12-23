// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
)

// The commands that eMSPs send to the CPO parties of the multi-party OCPI role, and the
// reservations that they made with them. PostgreSQL and the in-memory store implement it;
// Firestore returns ErrNotImplemented. Nothing here looks at the status of a tenant.

// OcpiCommandReserveNow is the command that makes or replaces a reservation.
const OcpiCommandReserveNow = "RESERVE_NOW"

// ocpiCommands are the commands (OCPI CommandType) that are stored.
var ocpiCommands = []string{"START_SESSION", "STOP_SESSION", "UNLOCK_CONNECTOR", OcpiCommandReserveNow, "CANCEL_RESERVATION"}

const (
	MaxOcpiUrlLength           = 255 // OCPI URL
	maxOcpiCommandResultLength = 24
)

// The OCPP ids of the reservations of eMSPs: above the ids that a caller of the API is
// likely to choose, within the integers of OCPP.
const (
	MinOcppReservationId = 1_000_000_000
	MaxOcppReservationId = math.MaxInt32
)

// OcpiCommand is a command of an eMSP that was given to a charge station. The request is
// not kept: it holds the token of a driver.
type OcpiCommand struct {
	// Id (UUID) is the id of its command in the command queue too, and the id of the
	// authorization that a START_SESSION or RESERVE_NOW made.
	Id              string
	OrgId           string
	PartyRef        string // our party (OcpiTenantParty.Id)
	ConnectionId    string
	EmspCountryCode string // the eMSP that sent it, and gets the result
	EmspPartyId     string
	Command         string // OCPI CommandType
	// ResponseUrl is where the result goes. It can hold a secret of the eMSP: it is not
	// logged and not exported.
	ResponseUrl string
	StationKey  string
	// OcppReservationId is the reservation of a RESERVE_NOW or CANCEL_RESERVATION.
	OcppReservationId *int
	DeadlineAt        time.Time // without a result by then the result is TIMEOUT
	Result            *string   // OCPI CommandResultType, once it is known
	ResultMessage     *string
	DeliveredAt       *time.Time // when the eMSP got the result
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// OcpiReservation says which OCPP reservation the reservation of an eMSP is. Whether it
// still runs is said by the Reservation with that id, which exists once the charge
// station accepted it.
type OcpiReservation struct {
	OrgId             string
	PartyRef          string
	ConnectionId      string
	EmspCountryCode   string
	EmspPartyId       string
	ReservationId     string // the id that the eMSP gave it, the same in any case
	OcppReservationId int
	StationKey        string
	EvseUid           *string // nil: any EVSE of the station
	ExpiryDate        time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time // optimistic concurrency token for SaveOcpiReservation
}

// OcpiCommandStore holds the commands and the reservations of the eMSPs. Get methods
// return nil, nil when there is no such record.
type OcpiCommandStore interface {
	// CreateOcpiCommand stores the command without a result; CreatedAt and UpdatedAt are
	// set by the store. ErrAlreadyExists when there is a command with the id, ErrNotFound
	// when the connection or the party (of the org) does not exist.
	CreateOcpiCommand(ctx context.Context, c *OcpiCommand) error
	GetOcpiCommand(ctx context.Context, id string) (*OcpiCommand, error)
	// SetOcpiCommandResult sets the result of a command that has none: the first result
	// stays, whoever sets it. False when nothing was set.
	SetOcpiCommandResult(ctx context.Context, id, result string, message *string, at time.Time) (bool, error)
	// MarkOcpiCommandDelivered sets DeliveredAt; ErrNotFound when there is no such command.
	MarkOcpiCommandDelivered(ctx context.Context, id string, at time.Time) error
	// ListOverdueOcpiCommands returns the commands without a result whose deadline is
	// before now, the oldest deadline first.
	ListOverdueOcpiCommands(ctx context.Context, now time.Time, limit int) ([]*OcpiCommand, error)
	// ListOcpiReserveCommands returns the RESERVE_NOW commands of the org for the OCPP
	// reservation id, the newest first: a reservation that was replaced has several.
	ListOcpiReserveCommands(ctx context.Context, orgId string, ocppReservationId int) ([]*OcpiCommand, error)
	// PurgeOcpiCommands deletes the commands created and the reservations that expired
	// before the time, and returns how many.
	PurgeOcpiCommands(ctx context.Context, before time.Time) (int64, error)

	// NextOcppReservationId gives an id between MinOcppReservationId and
	// MaxOcppReservationId that no reservation has.
	NextOcppReservationId(ctx context.Context) (int, error)
	GetOcpiReservation(ctx context.Context, partyRef, emspCountryCode, emspPartyId, reservationId string) (*OcpiReservation, error)
	// SaveOcpiReservation stores a new reservation when UpdatedAt is zero, else replaces
	// the one that was read with that UpdatedAt; both set UpdatedAt. ErrVersionConflict,
	// and nothing is written, when somebody else stored or changed it meanwhile.
	// ErrAlreadyExists when another reservation has the OCPP id, ErrNotFound when the
	// connection or the party (of the org) does not exist.
	SaveOcpiReservation(ctx context.Context, r *OcpiReservation) error
}

// CheckOcpiCommand says what is wrong with a command that is to be stored, or nil.
func CheckOcpiCommand(c *OcpiCommand) error {
	switch {
	case c == nil:
		return errors.New("ocpi command: no command")
	case uuid.Validate(c.Id) != nil:
		return errors.New("ocpi command: the id is not a UUID")
	case uuid.Validate(c.OrgId) != nil, uuid.Validate(c.ConnectionId) != nil:
		return fmt.Errorf("ocpi command %s: the org or the connection is not a UUID", c.Id)
	case !validOcpiPartyRef(c.PartyRef):
		return fmt.Errorf("ocpi command %s: the party must have 1 to %d characters", c.Id, MaxOcpiPartyRefLength)
	case !slices.Contains(ocpiCommands, c.Command):
		return fmt.Errorf("ocpi command %s: unknown command %q", c.Id, c.Command)
	case !validOcpiId(c.ResponseUrl, MaxOcpiUrlLength):
		return fmt.Errorf("ocpi command %s: the response url must have 1 to %d characters", c.Id, MaxOcpiUrlLength)
	case !validOcpiId(c.StationKey, MaxOcpiStationKeyLength):
		return fmt.Errorf("ocpi command %s: the station key must have 1 to %d characters", c.Id, MaxOcpiStationKeyLength)
	case c.OcppReservationId != nil && !validOcppReservationId(*c.OcppReservationId):
		return fmt.Errorf("ocpi command %s: the OCPP reservation id %d is out of range", c.Id, *c.OcppReservationId)
	case c.DeadlineAt.IsZero():
		return fmt.Errorf("ocpi command %s: no deadline", c.Id)
	}
	return checkOcpiEmsp("ocpi command "+c.Id, c.EmspCountryCode, c.EmspPartyId)
}

// CheckOcpiCommandResult says what is wrong with a result that is to be stored, or nil.
func CheckOcpiCommandResult(id, result string) error {
	if !validOcpiId(result, maxOcpiCommandResultLength) {
		return fmt.Errorf("ocpi command %s: the result must have 1 to %d characters", id, maxOcpiCommandResultLength)
	}
	return nil
}

func validOcppReservationId(id int) bool {
	return id >= MinOcppReservationId && id <= MaxOcppReservationId
}

// CheckOcpiReservation says what is wrong with a reservation that is to be stored, or nil.
func CheckOcpiReservation(r *OcpiReservation) error {
	switch {
	case r == nil:
		return errors.New("ocpi reservation: no reservation")
	case !validOcpiId(r.ReservationId, MaxOcpiObjectIdLength):
		return fmt.Errorf("ocpi reservation: the id must have 1 to %d characters", MaxOcpiObjectIdLength)
	case uuid.Validate(r.OrgId) != nil, uuid.Validate(r.ConnectionId) != nil:
		return fmt.Errorf("ocpi reservation %s: the org or the connection is not a UUID", r.ReservationId)
	case !validOcpiPartyRef(r.PartyRef):
		return fmt.Errorf("ocpi reservation %s: the party must have 1 to %d characters", r.ReservationId, MaxOcpiPartyRefLength)
	case !validOcppReservationId(r.OcppReservationId):
		return fmt.Errorf("ocpi reservation %s: the OCPP reservation id %d is out of range", r.ReservationId, r.OcppReservationId)
	case !validOcpiId(r.StationKey, MaxOcpiStationKeyLength):
		return fmt.Errorf("ocpi reservation %s: the station key must have 1 to %d characters", r.ReservationId, MaxOcpiStationKeyLength)
	case !validOptionalOcpiId(r.EvseUid, MaxOcpiObjectIdLength):
		return fmt.Errorf("ocpi reservation %s: the EVSE uid must have 1 to %d characters", r.ReservationId, MaxOcpiObjectIdLength)
	case r.ExpiryDate.IsZero():
		return fmt.Errorf("ocpi reservation %s: no expiry date", r.ReservationId)
	}
	return checkOcpiEmsp("ocpi reservation "+r.ReservationId, r.EmspCountryCode, r.EmspPartyId)
}
