// SPDX-License-Identifier: Apache-2.0

package ocpp201_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/handlers/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	types "github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"k8s.io/utils/clock"
)

// The notifications of a station on a transfer go to the command tracker as they came,
// after the store has them; a tracker that breaks does not fail the answer.
func TestTransferNotificationsGoToTheCommandTracker(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		notification string
		handler      func(*inmemory.Store, ocpp201.CommandTracker) func(context.Context, string, ocpp.Request) (ocpp.Response, error)
		request      ocpp.Request
		payload      string
		stored       func(*testing.T, *inmemory.Store) string
	}{
		{
			notification: "FirmwareStatusNotification",
			handler: func(s *inmemory.Store, tr ocpp201.CommandTracker) func(context.Context, string, ocpp.Request) (ocpp.Response, error) {
				return ocpp201.FirmwareStatusNotificationHandler{Store: s, CommandTracker: tr}.HandleCall
			},
			request: &types.FirmwareStatusNotificationRequestJson{Status: types.FirmwareStatusEnumTypeInstalled, RequestId: makePtr(4)},
			payload: `{"requestId":4,"status":"Installed"}`,
			stored: func(t *testing.T, s *inmemory.Store) string {
				status, err := s.GetFirmwareUpdateStatus(ctx, "cs001")
				require.NoError(t, err)
				return string(status.Status)
			},
		},
		{
			notification: "PublishFirmwareStatusNotification",
			handler: func(s *inmemory.Store, tr ocpp201.CommandTracker) func(context.Context, string, ocpp.Request) (ocpp.Response, error) {
				return ocpp201.PublishFirmwareStatusNotificationHandler{Store: s, CommandTracker: tr}.HandleCall
			},
			request: &types.PublishFirmwareStatusNotificationRequestJson{
				Status:    types.PublishFirmwareStatusEnumTypePublished,
				Location:  []string{"https://files.example.com/firmware.bin"},
				RequestId: makePtr(5),
			},
			payload: `{"status":"Published","location":["https://files.example.com/firmware.bin"],"requestId":5}`,
			stored: func(t *testing.T, s *inmemory.Store) string {
				status, err := s.GetPublishFirmwareStatus(ctx, "cs001")
				require.NoError(t, err)
				return string(status.Status)
			},
		},
		{
			notification: "LogStatusNotification",
			handler: func(s *inmemory.Store, tr ocpp201.CommandTracker) func(context.Context, string, ocpp.Request) (ocpp.Response, error) {
				return ocpp201.LogStatusNotificationHandler{Store: s, CommandTracker: tr}.HandleCall
			},
			request: &types.LogStatusNotificationRequestJson{Status: types.UploadLogStatusEnumTypeUploaded, RequestId: makePtr(6)},
			payload: `{"requestId":6,"status":"Uploaded"}`,
			stored: func(t *testing.T, s *inmemory.Store) string {
				status, err := s.GetDiagnosticsStatus(ctx, "cs001")
				require.NoError(t, err)
				return string(status.Status)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.notification, func(t *testing.T) {
			for _, panics := range []bool{false, true} {
				engine := inmemory.NewStore(clock.RealClock{})
				tracker := &recordingTracker{panics: panics}

				_, err := c.handler(engine, tracker)(ctx, "cs001", c.request)
				require.NoError(t, err)

				assert.NotEmpty(t, c.stored(t, engine))
				if panics {
					assert.Empty(t, tracker.told)
				} else {
					assert.Equal(t, []string{c.notification + " cs001 " + c.payload}, tracker.told)
				}
			}
		})
	}
}
