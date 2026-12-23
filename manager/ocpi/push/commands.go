// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"log/slog"
	"net/http"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/ocpi/peer"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// CommandsRenderer renders the results of the commands of the eMSPs: a POST of the result
// to the response_url of the command, whose id is the object key of the push.
type CommandsRenderer struct {
	Commands store.OcpiCommandStore
	Tx       store.Transactor
	Client   *peer.Client
	Clock    clock.PassiveClock
	Retry    RetryPolicy
}

var _ Renderer = (*CommandsRenderer)(nil)

func (r *CommandsRenderer) Module() v221.ModuleID { return v221.ModuleCommands }

func (r *CommandsRenderer) Policy() RetryPolicy { return r.Retry }

func (r *CommandsRenderer) Render(ctx context.Context, _ *store.Tenant, _ *store.OcpiTenantParty, conn *store.OcpiConnection, item *store.OcpiPushItem) (*Request, error) {
	var command *store.OcpiCommand
	// in a transaction, so that it reads the primary: the result was stored a moment ago
	err := r.Tx.RunInTx(ctx, func(ctx context.Context) (err error) {
		command, err = r.Commands.GetOcpiCommand(ctx, item.ObjectKey)
		return err
	})
	if err != nil {
		return nil, err
	}
	if command == nil || command.Result == nil {
		return nil, ErrSkip
	}
	// the connection may have moved to another host since the command came
	if err := r.Client.CheckResponseURL(conn, command.ResponseUrl); err != nil {
		slog.Warn("ocpi push: the result of a command is not sent: its response_url is not one of the peer any more",
			"connection_id", conn.Id, "command_id", command.Id)
		return nil, ErrSkip
	}
	return &Request{Method: http.MethodPost, URL: command.ResponseUrl, ToCountryCode: command.EmspCountryCode, ToPartyId: command.EmspPartyId,
		Body: v221.CommandResult{Result: v221.CommandResultType(*command.Result)}}, nil
}

func (r *CommandsRenderer) OnDelivered(ctx context.Context, _ *store.OcpiConnection, item *store.OcpiPushItem, _ *peer.Response) error {
	return r.Commands.MarkOcpiCommandDelivered(ctx, item.ObjectKey, r.Clock.Now())
}
