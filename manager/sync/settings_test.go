// SPDX-License-Identifier: Apache-2.0

package sync_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thoughtworks/maeve-csms/manager/ocpp"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp16"
	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/sync"
	"golang.org/x/exp/slog"
	"k8s.io/utils/clock"
)

type callEvent struct {
	chargeStationId string
	request         ocpp.Request
}

type mockCallMaker struct {
	engine     store.Engine
	callEvents []callEvent
	updateFn   updateFn
}

type updateFn func(ctx context.Context, engine store.Engine, chargeStationId string, req ocpp.Request) error

func (m *mockCallMaker) Send(ctx context.Context, chargeStationId string, request ocpp.Request) error {
	m.callEvents = append(m.callEvents, callEvent{
		chargeStationId: chargeStationId,
		request:         request,
	})
	if m.updateFn != nil {
		return m.updateFn(ctx, m.engine, chargeStationId, request)
	}
	return nil
}

func updateV16StatusToAccepted(ctx context.Context, engine store.Engine, chargeStationId string, request ocpp.Request) error {
	req := request.(*ocpp16.ChangeConfigurationJson)
	return engine.UpdateChargeStationSettings(ctx, chargeStationId, &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			req.Key: {Value: req.Value, Status: store.ChargeStationSettingStatusAccepted},
		},
	})
}

func updateV201StatusToAccepted(ctx context.Context, engine store.Engine, chargeStationId string, request ocpp.Request) error {
	req := request.(*ocpp201.SetVariablesRequestJson)
	updatedSettings := make(map[string]*store.ChargeStationSetting)
	for _, variable := range req.SetVariableData {
		name := variableDataToName(variable)
		updatedSettings[name] = &store.ChargeStationSetting{
			Value:  variable.AttributeValue,
			Status: store.ChargeStationSettingStatusAccepted,
		}
	}
	return engine.UpdateChargeStationSettings(ctx, chargeStationId, &store.ChargeStationSettings{
		Settings: updatedSettings,
	})
}

func variableDataToName(variable ocpp201.SetVariableDataType) string {
	s := variable.Component.Name
	if variable.Component.Instance != nil || variable.Component.Evse != nil {
		s += ";"
		if variable.Component.Instance != nil {
			s += *variable.Component.Instance
		}
		if variable.Component.Evse != nil {
			s += fmt.Sprintf(";%d", variable.Component.Evse.Id)
		}
	}
	s += fmt.Sprintf("/%s", variable.Variable.Name)
	if variable.Variable.Instance != nil || variable.AttributeType != nil {
		s += ";"
		if variable.Variable.Instance != nil {
			s += *variable.Variable.Instance
		}
		if variable.AttributeType != nil {
			s += fmt.Sprintf(";%s", *variable.AttributeType)
		}
	}
	return s
}

type updateWithNoResponse struct {
	updateAttempts []time.Time
}

func (u *updateWithNoResponse) update(context.Context, store.Engine, string, ocpp.Request) error {
	u.updateAttempts = append(u.updateAttempts, time.Now())
	return nil
}

func TestSyncV16Settings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	engine := inmemory.NewStore(clock.RealClock{})

	err := engine.SetChargeStationRuntimeDetails(ctx, "cs001", &store.ChargeStationRuntimeDetails{
		OcppVersion: "1.6",
	})
	require.NoError(t, err)
	err = engine.SetChargeStationRuntimeDetails(ctx, "cs002", &store.ChargeStationRuntimeDetails{
		OcppVersion: "1.6",
	})
	require.NoError(t, err)
	err = engine.UpdateChargeStationSettings(ctx, "cs001", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo": {Value: "bar", Status: "Pending"},
			"baz": {Value: "qux", Status: "Pending"},
		},
	})
	require.NoError(t, err)
	err = engine.UpdateChargeStationSettings(ctx, "cs002", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo": {Value: "bar", Status: "Pending"},
		},
	})
	require.NoError(t, err)

	v16CallMaker := &mockCallMaker{engine: engine, updateFn: updateV16StatusToAccepted}
	sync.SyncSettings(ctx, engine, clock.RealClock{}, v16CallMaker, nil, 100*time.Millisecond, 500*time.Millisecond)

	settings, err := engine.LookupChargeStationSettings(ctx, "cs001")
	require.NoError(t, err)
	assert.Len(t, settings.Settings, 2)
	for _, v := range settings.Settings {
		assert.Equal(t, store.ChargeStationSettingStatusAccepted, v.Status)
	}

	settings, err = engine.LookupChargeStationSettings(ctx, "cs002")
	require.NoError(t, err)
	assert.Len(t, settings.Settings, 1)
	for _, v := range settings.Settings {
		assert.Equal(t, store.ChargeStationSettingStatusAccepted, v.Status)
	}
}

// cycleCountingEngine counts the sync cycles: the sync loop lists the charge station
// settings once at the start of every cycle.
type cycleCountingEngine struct {
	store.Engine
	cycle atomic.Int32
}

func (e *cycleCountingEngine) ListChargeStationSettings(ctx context.Context, pageSize int, previousChargeStationId string) ([]*store.ChargeStationSettings, error) {
	e.cycle.Add(1)
	return e.Engine.ListChargeStationSettings(ctx, pageSize, previousChargeStationId)
}

func TestSyncV16SettingsSendsAllPendingSettingsInOneCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	engine := &cycleCountingEngine{Engine: inmemory.NewStore(clock.RealClock{})}

	err := engine.SetChargeStationRuntimeDetails(ctx, "cs001", &store.ChargeStationRuntimeDetails{
		OcppVersion: "1.6",
	})
	require.NoError(t, err)
	err = engine.UpdateChargeStationSettings(ctx, "cs001", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo": {Value: "bar", Status: store.ChargeStationSettingStatusPending},
			"baz": {Value: "qux", Status: store.ChargeStationSettingStatusPending},
		},
	})
	require.NoError(t, err)

	// the charge station never answers, so both settings stay pending
	sentInCycle := make(map[string][]int32)
	v16CallMaker := &mockCallMaker{engine: engine, updateFn: func(_ context.Context, _ store.Engine, _ string, request ocpp.Request) error {
		req := request.(*ocpp16.ChangeConfigurationJson)
		sentInCycle[req.Key] = append(sentInCycle[req.Key], engine.cycle.Load())
		return nil
	}}

	// several cycles run, but the retry time is far away: each setting is sent once
	started := time.Now()
	sync.SyncSettings(ctx, engine, clock.RealClock{}, v16CallMaker, nil, 100*time.Millisecond, time.Hour)

	require.Greater(t, engine.cycle.Load(), int32(1), "expected more than one sync cycle to run")
	require.Len(t, v16CallMaker.callEvents, 2)
	require.Len(t, sentInCycle["foo"], 1)
	require.Len(t, sentInCycle["baz"], 1)
	assert.Equal(t, sentInCycle["foo"][0], sentInCycle["baz"][0], "both settings should be sent in the same cycle")

	// marking one setting as sent must not drop the other one: both are still stored,
	// pending, and are not retried before the retry time
	settings, err := engine.LookupChargeStationSettings(ctx, "cs001")
	require.NoError(t, err)
	require.Len(t, settings.Settings, 2)
	for name, want := range map[string]string{"foo": "bar", "baz": "qux"} {
		got := settings.Settings[name]
		require.NotNil(t, got, name)
		assert.Equal(t, want, got.Value)
		assert.Equal(t, store.ChargeStationSettingStatusPending, got.Status)
		assert.True(t, got.SendAfter.After(started.Add(59*time.Minute)), "%s: send after %s", name, got.SendAfter)
	}
}

func TestSyncV16SettingsRetryAfterDelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	engine := inmemory.NewStore(clock.RealClock{})

	err := engine.SetChargeStationRuntimeDetails(ctx, "cs001", &store.ChargeStationRuntimeDetails{
		OcppVersion: "1.6",
	})
	require.NoError(t, err)

	err = engine.UpdateChargeStationSettings(ctx, "cs001", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo": {Value: "bar", Status: "Pending"},
		},
	})
	require.NoError(t, err)

	updater := updateWithNoResponse{}
	v16CallMaker := &mockCallMaker{engine: engine, updateFn: updater.update}
	sync.SyncSettings(ctx, engine, clock.RealClock{}, v16CallMaker, nil, 100*time.Millisecond, 400*time.Millisecond)

	require.Equal(t, 3, len(updater.updateAttempts))
	assert.True(t, updater.updateAttempts[1].After(updater.updateAttempts[0].Add(400*time.Millisecond)))
	assert.True(t, updater.updateAttempts[2].After(updater.updateAttempts[1].Add(400*time.Millisecond)))
}

func TestSyncV201Variables(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	engine := inmemory.NewStore(clock.RealClock{})

	err := engine.SetChargeStationRuntimeDetails(ctx, "cs001", &store.ChargeStationRuntimeDetails{
		OcppVersion: "2.0.1",
	})
	require.NoError(t, err)
	err = engine.SetChargeStationRuntimeDetails(ctx, "cs002", &store.ChargeStationRuntimeDetails{
		OcppVersion: "2.0.1",
	})
	require.NoError(t, err)
	err = engine.UpdateChargeStationSettings(ctx, "cs001", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo/fam": {Value: "bar", Status: "Pending"},
			"baz/bam": {Value: "qux", Status: "Pending"},
		},
	})
	require.NoError(t, err)
	err = engine.UpdateChargeStationSettings(ctx, "cs002", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo/fam": {Value: "bar", Status: "Pending"},
		},
	})
	require.NoError(t, err)

	v201CallMaker := &mockCallMaker{engine: engine, updateFn: updateV201StatusToAccepted}
	sync.SyncSettings(ctx, engine, clock.RealClock{}, nil, v201CallMaker, 100*time.Millisecond, 500*time.Millisecond)

	settings, err := engine.LookupChargeStationSettings(ctx, "cs001")
	require.NoError(t, err)
	assert.Len(t, settings.Settings, 2)
	for _, v := range settings.Settings {
		assert.Equal(t, store.ChargeStationSettingStatusAccepted, v.Status)
	}

	settings, err = engine.LookupChargeStationSettings(ctx, "cs002")
	require.NoError(t, err)
	assert.Len(t, settings.Settings, 1)
	for _, v := range settings.Settings {
		assert.Equal(t, store.ChargeStationSettingStatusAccepted, v.Status)
	}
}

func TestSyncV201SettingsRetryAfterDelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	engine := inmemory.NewStore(clock.RealClock{})

	err := engine.SetChargeStationRuntimeDetails(ctx, "cs001", &store.ChargeStationRuntimeDetails{
		OcppVersion: "2.0.1",
	})
	require.NoError(t, err)

	err = engine.UpdateChargeStationSettings(ctx, "cs001", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo/fam": {Value: "bar", Status: "Pending"},
		},
	})
	require.NoError(t, err)

	updater := updateWithNoResponse{}
	v201CallMaker := &mockCallMaker{engine: engine, updateFn: updater.update}
	sync.SyncSettings(ctx, engine, clock.RealClock{}, nil, v201CallMaker, 100*time.Millisecond, 400*time.Millisecond)

	require.Equal(t, 3, len(updater.updateAttempts))
	assert.True(t, updater.updateAttempts[1].After(updater.updateAttempts[0].Add(400*time.Millisecond)))
	assert.True(t, updater.updateAttempts[2].After(updater.updateAttempts[1].Add(400*time.Millisecond)))
}

func TestSyncSettingsWithManyChargeStations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	engine := inmemory.NewStore(clock.RealClock{})

	for i := 0; i < 150; i++ {
		csId := fmt.Sprintf("cs%3d", i)
		err := engine.SetChargeStationRuntimeDetails(ctx, csId, &store.ChargeStationRuntimeDetails{
			OcppVersion: "1.6",
		})
		require.NoError(t, err)
		err = engine.UpdateChargeStationSettings(ctx, csId, &store.ChargeStationSettings{
			Settings: map[string]*store.ChargeStationSetting{
				"foo": {Value: "bar", Status: "Accepted"},
			},
		})
		require.NoError(t, err)
	}
	for i := 150; i < 300; i++ {
		csId := fmt.Sprintf("cs%3d", i)
		err := engine.SetChargeStationRuntimeDetails(ctx, csId, &store.ChargeStationRuntimeDetails{
			OcppVersion: "2.0.1",
		})
		require.NoError(t, err)
		err = engine.UpdateChargeStationSettings(ctx, csId, &store.ChargeStationSettings{
			Settings: map[string]*store.ChargeStationSetting{
				"foo/fam": {Value: "bar", Status: "Accepted"},
			},
		})
		require.NoError(t, err)
	}

	err := engine.UpdateChargeStationSettings(ctx, "cs133", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo": {Value: "bar2", Status: "Pending"},
		},
	})
	require.NoError(t, err)

	err = engine.UpdateChargeStationSettings(ctx, "cs275", &store.ChargeStationSettings{
		Settings: map[string]*store.ChargeStationSetting{
			"foo/fam": {Value: "bar2", Status: "Pending"},
		},
	})
	require.NoError(t, err)

	v16CallMaker := &mockCallMaker{engine: engine, updateFn: updateV16StatusToAccepted}
	v201CallMaker := &mockCallMaker{engine: engine, updateFn: updateV201StatusToAccepted}
	sync.SyncSettings(ctx, engine, clock.RealClock{}, v16CallMaker, v201CallMaker, 100*time.Millisecond, 500*time.Millisecond)

	settings, err := engine.LookupChargeStationSettings(ctx, "cs133")
	require.NoError(t, err)
	assert.Len(t, settings.Settings, 1)
	for _, v := range settings.Settings {
		assert.Equal(t, store.ChargeStationSettingStatusAccepted, v.Status)
	}

	settings, err = engine.LookupChargeStationSettings(ctx, "cs275")
	require.NoError(t, err)
	assert.Len(t, settings.Settings, 1)
	for _, v := range settings.Settings {
		assert.Equal(t, store.ChargeStationSettingStatusAccepted, v.Status)
	}
}

// A setting can be the password of the charge station: no log line has the value of one,
// also when sending it fails.
func TestSyncSettingsLogsNoValue(t *testing.T) {
	const password = "0123456789abcdef0123456789abcdef01234567"

	for version, name := range map[string]string{
		"1.6":   "AuthorizationKey",
		"2.0.1": "SecurityCtrlr/BasicAuthPassword",
	} {
		t.Run(version, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			ctx := context.Background()
			engine := inmemory.NewStore(clock.RealClock{})
			require.NoError(t, engine.SetChargeStationRuntimeDetails(ctx, "cs001", &store.ChargeStationRuntimeDetails{OcppVersion: version}))
			require.NoError(t, engine.UpdateChargeStationSettings(ctx, "cs001", &store.ChargeStationSettings{
				Settings: map[string]*store.ChargeStationSetting{
					name: {Value: password, Status: store.ChargeStationSettingStatusPending},
				},
			}))
			callMaker := &mockCallMaker{engine: engine, updateFn: func(context.Context, store.Engine, string, ocpp.Request) error {
				return errors.New("not connected")
			}}

			sync.SyncSettingsOnce(ctx, engine, clock.RealClock{}, callMaker, callMaker, "", time.Minute)

			require.Len(t, callMaker.callEvents, 1)
			assert.Contains(t, logs.String(), "cs001")
			assert.Contains(t, logs.String(), name)
			assert.Contains(t, logs.String(), "not connected")
			assert.NotContains(t, logs.String(), password)
		})
	}
}
