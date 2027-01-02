// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package client

import "github.com/ravindu-rev/ruralz/internal/mqtt/packet"

// ConnectCodes returns the codes with which an MQTT listener of a Node answers the CONNECT of a
// device in version v, in order: those of a CONNACK in docs/architecture/07-multi-protocol.md
// "MQTT listeners" and "Embedded MQTT broker mode" that Exchange can ask for. In 3.1.1 they are
// return codes.
func ConnectCodes(v packet.Version) []packet.ReasonCode {
	if v == packet.V311 {
		return []packet.ReasonCode{packet.Success, packet.RefusedUnavailable, packet.RefusedCredentials, packet.RefusedNotAuthorized}
	}
	return []packet.ReasonCode{
		packet.Success, packet.UnspecifiedError, packet.BadUserNameOrPassword, packet.NotAuthorized, packet.ServerUnavailable,
		packet.PacketTooLarge, packet.QuotaExceeded,
	}
}

// MessageCodes returns the reason codes of the PUBACK with which a listener answers a message of
// QoS 1, in order. Nil is a version whose PUBACK has none.
func MessageCodes(v packet.Version) []packet.ReasonCode {
	if v == packet.V311 {
		return nil
	}
	return []packet.ReasonCode{
		packet.Success, packet.UnspecifiedError, packet.ImplementationSpecificError, packet.NotAuthorized, packet.TopicNameInvalid,
		packet.QuotaExceeded,
	}
}

// DisconnectCodes returns the reason codes of the DISCONNECT with which a listener ends the
// connection of a device that waits for its answer, in order. Nil is a version in which a server
// sends none.
func DisconnectCodes(v packet.Version) []packet.ReasonCode {
	if v == packet.V311 {
		return nil
	}
	return []packet.ReasonCode{
		packet.UnspecifiedError, packet.NotAuthorized, packet.ServerShuttingDown, packet.SessionTakenOver, packet.PacketTooLarge,
		packet.AdministrativeAction, packet.MaximumConnectTime,
	}
}
