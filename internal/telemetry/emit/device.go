// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package emit

// Versions of MQTT that a device connects with: 3.1.1, 5.0 (catalog.MQTTVersions).
const (
	MQTT311 = iota
	MQTT5
	NumMQTTVersions
)

// Results of a CONNECT: accepted, denied, unavailable, invalid, lost (catalog.MQTTConnectResults).
const (
	ConnectAccepted = iota
	ConnectDenied
	ConnectUnavailable
	ConnectInvalid
	ConnectLost
	NumConnectResults
)

// Reasons for which the connection of a signed-in device ended: disconnected, lost, invalid,
// taken_over, revoked, withdrawn, expired, superseded, resend, shutdown, fault
// (catalog.MQTTDisconnectReasons).
const (
	DisconnectByDevice = iota
	DisconnectLost
	DisconnectInvalid
	DisconnectTakenOver
	DisconnectRevoked
	DisconnectWithdrawn
	DisconnectExpired
	DisconnectSuperseded
	DisconnectResend
	DisconnectShutdown
	DisconnectFault
	NumDisconnectReasons
)

// Results of a message of a device: accepted, refused, dropped (catalog.IngressResults).
const (
	IngressAccepted = iota
	IngressRefused
	IngressDropped
	NumIngressResults
)

// DeviceMetrics are the handles of an mqtt or mqtts listener for its devices
// (docs/architecture/07-multi-protocol.md "MQTT listeners"). Those of an http or https listener record
// nothing.
type DeviceMetrics struct {
	// Connections is ruralz_mqtt_connections: the signed-in devices, by version.
	Connections [NumMQTTVersions]Gauge
	// Connects counts ruralz_mqtt_connects_total by version and the Connect* result, and Disconnects
	// counts ruralz_mqtt_disconnects_total by the Disconnect* reason. So Connections is how many were
	// accepted less how many were disconnected.
	Connects    [NumMQTTVersions][NumConnectResults]Counter
	Disconnects [NumDisconnectReasons]Counter
	// Messages counts ruralz_ingress_messages_total by the Ingress* result.
	Messages [NumIngressResults]Counter
}

// NoopDevices returns handles of a listener for its devices that record nothing.
func NoopDevices() DeviceMetrics {
	var m DeviceMetrics
	for v := range m.Connections {
		m.Connections[v] = noopAIGauge{}
		for r := range m.Connects[v] {
			m.Connects[v][r] = noopAICounter{}
		}
	}
	for r := range m.Disconnects {
		m.Disconnects[r] = noopAICounter{}
	}
	for r := range m.Messages {
		m.Messages[r] = noopAICounter{}
	}
	return m
}
