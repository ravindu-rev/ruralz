// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"errors"
	"fmt"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

// firstError is the first reason code that is an error.
const firstError = 0x80

// errShutsDown is the cause of a connection that ended because its broker shuts
// down.
var errShutsDown = errors.New("the broker shuts down")

// said returns what a broker says with a reason code, the text beside it and the
// name of another broker, where it has them. The client never goes to that one:
// an operator has to.
func said(code byte, text, other string) error {
	s := fmt.Sprintf("the broker says 0x%02X", code)
	if m := meaning(code); m != "" {
		s += " (" + m + ")"
	}
	if text != "" {
		s += ": " + wire.Quote(text)
	}
	if other != "" {
		s += ", and names another broker, which an Endpoint of the Upstream may be: " + wire.Quote(other)
	}
	return errors.New(s)
}

// noEntry returns why a broker refuses the connection with its CONNACK.
func noEntry(ack *paho.Connack) *messaging.Error {
	text, other := "", ""
	if p := ack.Properties; p != nil {
		text, other = p.ReasonString, p.ServerReference
	}
	cause := said(ack.ReasonCode, text, other)
	switch ack.ReasonCode {
	// The next CONNECT would be the same one, and refused as well.
	case packets.ConnackMalformedPacket, packets.ConnackProtocolError, packets.ConnackUnsupportedProtocolVersion,
		packets.ConnackInvalidClientID, packets.ConnackBadUsernameOrPassword, packets.ConnackNotAuthorized,
		packets.ConnackBanned, packets.ConnackBadAuthenticationMethod, packets.ConnackPacketTooLarge:
		return messaging.Refused(messaging.ReasonSignIn, cause)
	case packets.ConnackQuotaExceeded, packets.ConnackConnectionRateExceeded:
		return messaging.Refused(messaging.ReasonQuota, cause)
	}
	return messaging.Refused(messaging.ReasonBusy, cause)
}

// parted returns why a broker ended the connection with d.
func parted(d *packets.Disconnect) *messaging.Error {
	text, other := "", ""
	if p := d.Properties; p != nil {
		text, other = p.ReasonString, p.ServerReference
	}
	cause := said(d.ReasonCode, text, other)
	switch d.ReasonCode {
	case packets.DisconnectNotAuthorized:
		return messaging.Refused(messaging.ReasonSignIn, cause)
	case packets.DisconnectQuotaExceeded, packets.DisconnectMessageRateTooHigh, packets.DisconnectConnectionRateExceeded:
		return messaging.Refused(messaging.ReasonQuota, cause)
	case packets.DisconnectServerBusy, packets.DisconnectUseAnotherServer, packets.DisconnectServerMoved:
		return messaging.Refused(messaging.ReasonBusy, cause)
	case packets.DisconnectServerShuttingDown:
		cause = fmt.Errorf("%w: %w", errShutsDown, cause)
	}
	return wire.Broken(cause)
}

// confirmation returns what the PUBACK of a message says: nil once the broker
// has it, also when nobody gets it.
func confirmation(ack *packets.Puback) error {
	if ack.ReasonCode < firstError {
		return nil
	}
	text := ""
	if ack.Properties != nil {
		text = ack.Properties.ReasonString
	}
	return messaging.Refused(reason(ack.ReasonCode), said(ack.ReasonCode, text, ""))
}

// reason returns why a broker refuses a message with code. Beside those that
// MQTT has for a PUBACK, brokers use others that they have for a connection.
func reason(code byte) messaging.Reason {
	switch code {
	case packets.PubackNotAuthorized:
		return messaging.ReasonNotAllowed
	case packets.PubackTopicNameInvalid, packets.PubackPayloadFormatInvalid:
		return messaging.ReasonInvalid
	case packets.DisconnectPacketTooLarge:
		return messaging.ReasonTooLarge
	case packets.PubackQuotaExceeded:
		return messaging.ReasonQuota
	case packets.DisconnectRetainNotSupported, packets.DisconnectQoSNotSupported:
		return messaging.ReasonUnsupported
	}
	return messaging.ReasonBusy
}

// meaning returns the name of a reason code (MQTT 5.0 section 2.4).
func meaning(code byte) string {
	switch code {
	case packets.DisconnectNormalDisconnection:
		return "normal disconnection"
	case packets.DisconnectUnspecifiedError:
		return "unspecified error"
	case packets.DisconnectMalformedPacket:
		return "malformed packet"
	case packets.DisconnectProtocolError:
		return "protocol error"
	case packets.DisconnectImplementationSpecificError:
		return "implementation specific error"
	case packets.ConnackUnsupportedProtocolVersion:
		return "unsupported protocol version"
	case packets.ConnackInvalidClientID:
		return "client identifier not valid"
	case packets.ConnackBadUsernameOrPassword:
		return "bad user name or password"
	case packets.DisconnectNotAuthorized:
		return "not authorized"
	case packets.ConnackServerUnavailable:
		return "server unavailable"
	case packets.DisconnectServerBusy:
		return "server busy"
	case packets.ConnackBanned:
		return "banned"
	case packets.DisconnectServerShuttingDown:
		return "server shutting down"
	case packets.ConnackBadAuthenticationMethod:
		return "bad authentication method"
	case packets.DisconnectKeepAliveTimeout:
		return "keep alive timeout"
	case packets.DisconnectSessionTakenOver:
		return "session taken over"
	case packets.DisconnectTopicNameInvalid:
		return "topic name invalid"
	case packets.PubackPacketIdentifierInUse:
		return "packet identifier in use"
	case packets.DisconnectReceiveMaximumExceeded:
		return "receive maximum exceeded"
	case packets.DisconnectTopicAliasInvalid:
		return "topic alias invalid"
	case packets.DisconnectPacketTooLarge:
		return "packet too large"
	case packets.DisconnectMessageRateTooHigh:
		return "message rate too high"
	case packets.DisconnectQuotaExceeded:
		return "quota exceeded"
	case packets.DisconnectAdministrativeAction:
		return "administrative action"
	case packets.DisconnectPayloadFormatInvalid:
		return "payload format invalid"
	case packets.DisconnectRetainNotSupported:
		return "retain not supported"
	case packets.DisconnectQoSNotSupported:
		return "QoS not supported"
	case packets.DisconnectUseAnotherServer:
		return "use another server"
	case packets.DisconnectServerMoved:
		return "server moved"
	case packets.DisconnectConnectionRateExceeded:
		return "connection rate exceeded"
	case packets.DisconnectMaximumConnectTime:
		return "maximum connect time"
	}
	return ""
}
