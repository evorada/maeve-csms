// SPDX-License-Identifier: Apache-2.0

package inmemory_test

import (
	"testing"

	"k8s.io/utils/clock"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"github.com/thoughtworks/maeve-csms/manager/store/inmemory"
	"github.com/thoughtworks/maeve-csms/manager/store/storetest"
)

func TestSessionRuleStore(t *testing.T) {
	storetest.TestSessionRuleStore(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestSessionRuleEvents(t *testing.T) {
	storetest.TestSessionRuleEvents(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestSessionRuleEnergyUsage(t *testing.T) {
	storetest.TestSessionRuleEnergyUsage(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}

func TestTransactionTokenGroup(t *testing.T) {
	storetest.TestTransactionTokenGroup(t, func(t *testing.T) store.Engine {
		return inmemory.NewStore(clock.RealClock{})
	})
}
