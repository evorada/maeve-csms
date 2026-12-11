// SPDX-License-Identifier: Apache-2.0

package server

// NewInternalTLSConfigWithClock is NewInternalTLSConfig with the clock and the interval
// of the certificate reload, so that the tests can move the time on.
var NewInternalTLSConfigWithClock = newInternalTLSConfig
