// SPDX-License-Identifier: Apache-2.0

package push_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/events"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/push"
	"github.com/thoughtworks/maeve-csms/manager/ocpi/v221"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/transport/nats/natstest"
)

func TestAStatusChangeReachesThePeer(t *testing.T) {
	ctx := context.Background()
	_, url := natstest.RunServer(t, true)
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	require.NoError(t, events.EnsureStream(ctx, js, events.StreamConfig{Name: events.DefaultStreamName,
		Subjects: []string{"cpms.>"}, MaxAge: time.Hour, Replicas: 1, Duplicates: time.Minute}))

	f := newFixture(t)
	conn := f.connection(t, store.OcpiConnectionKindDirect)
	loc, evse := f.location(t, "LOC1", true)
	require.NoError(t, f.store.SetChargeStationStatus(ctx, testStation, &store.ChargeStationStatus{Connected: true}))
	require.NoError(t, f.store.SetConnectorStatus(ctx, testStation, evse.OcppEvseId,
		&store.ConnectorStatus{EvseId: evse.OcppEvseId, ConnectorId: evse.OcppEvseId, Status: "Charging"}))
	cc, err := push.StartConsumer(ctx, js, events.DefaultStreamName, push.DefaultConsumer, f.enqueuer, push.Subjects(events.DefaultSubjectPrefix))
	require.NoError(t, err)
	t.Cleanup(cc.Stop)

	data, err := json.Marshal(events.ConnectorStatusChangedData{StationKey: testStation, EvseId: evse.OcppEvseId,
		ConnectorId: evse.OcppEvseId, Status: "Charging", Timestamp: testNow})
	require.NoError(t, err)
	body, err := json.Marshal(events.CloudEvent{SpecVersion: "1.0", Id: "e1", Source: "urn:cpms",
		Type: "cpms." + events.TypeConnectorStatusChanged, OrgId: testOrg, Data: data})
	require.NoError(t, err)
	_, err = js.Publish(ctx, "cpms."+events.TypeConnectorStatusChanged+"."+testOrg, body)
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(f.pushes(t, conn, store.OcpiPushPending)) == 1 }, 10*time.Second, 20*time.Millisecond)
	f.process(t)
	patches := f.emsp.RequestsTo(http.MethodPatch, locationsPath+loc.OcpiId+"/"+evse.Id)
	require.Len(t, patches, 1)
	patch := decodeBody[v221.EVSEStatusPatch](t, patches[0])
	assert.Equal(t, v221.StatusCharging, patch.Status)
	assert.False(t, patch.LastUpdated.IsZero())
	assert.Empty(t, f.pushes(t, conn, ""), "the push is done")
}
