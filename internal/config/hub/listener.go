// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import "github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"

// OverTLS reports whether a listener of protocol p terminates TLS, and so needs certificates: https
// and mqtts.
func OverTLS(p v1alpha1.ListenerProtocol) bool {
	return p == v1alpha1.ListenerProtocolHTTPS || p == v1alpha1.ListenerProtocolMQTTS
}

// TakesDevices reports whether a listener of protocol p takes devices, which connect with MQTT and
// publish, and no HTTP request: mqtt and mqtts
// (docs/architecture/07-multi-protocol.md "MQTT listeners").
func TakesDevices(p v1alpha1.ListenerProtocol) bool {
	return p == v1alpha1.ListenerProtocolMQTT || p == v1alpha1.ListenerProtocolMQTTS
}

// SignsIn reports whether a Policy of type t can be the mqtt.authentication of a listener, which signs
// devices in: each type that authenticates a client.
func SignsIn(t v1alpha1.PolicyType) bool {
	switch t {
	case v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeAuthAPIKey, v1alpha1.PolicyTypeAuthBasic, v1alpha1.PolicyTypeAuthMTLS:
		return true
	default:
		return false
	}
}
