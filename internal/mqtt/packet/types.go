// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

// Version is the Protocol Level that a CONNECT names.
type Version uint8

const (
	// V311 is MQTT 3.1.1.
	V311 Version = 4
	// V5 is MQTT 5.0.
	V5 Version = 5
)

// String returns the version as its standard writes it.
func (v Version) String() string {
	switch v {
	case V311:
		return "3.1.1"
	case V5:
		return "5.0"
	default:
		return "unknown"
	}
}

// Side is one end of a connection.
type Side uint8

const (
	// Client is the end that opened the connection.
	Client Side = 1 << iota
	// Server is the other end.
	Server

	// both is what either end sends.
	both = Client | Server
)

// String returns "client" or "server".
func (s Side) String() string {
	switch s {
	case Client:
		return "client"
	case Server:
		return "server"
	default:
		return "unknown"
	}
}

// Type is the type of a control packet.
type Type uint8

// The control packets of MQTT 5.0, which 3.1.1 has too but for AUTH.
const (
	TypeConnect Type = iota + 1
	TypeConnack
	TypePublish
	TypePuback
	TypePubrec
	TypePubrel
	TypePubcomp
	TypeSubscribe
	TypeSuback
	TypeUnsubscribe
	TypeUnsuback
	TypePingreq
	TypePingresp
	TypeDisconnect
	TypeAuth
)

// String returns the name that the standards give the type.
func (t Type) String() string {
	switch t {
	case TypeConnect:
		return "CONNECT"
	case TypeConnack:
		return "CONNACK"
	case TypePublish:
		return "PUBLISH"
	case TypePuback:
		return "PUBACK"
	case TypePubrec:
		return "PUBREC"
	case TypePubrel:
		return "PUBREL"
	case TypePubcomp:
		return "PUBCOMP"
	case TypeSubscribe:
		return "SUBSCRIBE"
	case TypeSuback:
		return "SUBACK"
	case TypeUnsubscribe:
		return "UNSUBSCRIBE"
	case TypeUnsuback:
		return "UNSUBACK"
	case TypePingreq:
		return "PINGREQ"
	case TypePingresp:
		return "PINGRESP"
	case TypeDisconnect:
		return "DISCONNECT"
	case TypeAuth:
		return "AUTH"
	default:
		return "unknown packet"
	}
}

// flags returns the low four bits of the first byte of a packet of type t, which
// are fixed for every type but PUBLISH.
func (t Type) flags() byte {
	switch t {
	case TypePubrel, TypeSubscribe, TypeUnsubscribe:
		return 0b0010
	default:
		return 0
	}
}

// senders returns which ends of a connection of version v send packets of type t.
func (t Type) senders(v Version) Side {
	switch t {
	case TypeConnect, TypeSubscribe, TypeUnsubscribe, TypePingreq:
		return Client
	case TypeConnack, TypeSuback, TypeUnsuback, TypePingresp:
		return Server
	case TypeDisconnect:
		if v == V311 {
			return Client
		}
		return both
	default:
		return both
	}
}

// QoS is the Quality of Service of a message.
type QoS uint8

const (
	// AtMostOnce is a message without an acknowledgment.
	AtMostOnce QoS = iota
	// AtLeastOnce is one that a PUBACK acknowledges.
	AtLeastOnce
	// ExactlyOnce is one that takes the exchange of PUBREC, PUBREL and PUBCOMP.
	ExactlyOnce
)

// MaxSize is the size of the largest packet that the protocol can say: a first
// byte, the four bytes of the longest Remaining Length, and as many bytes as that
// says.
const MaxSize = 1 + 4 + maxVarint

// Packet is a control packet: *Connect, *Connack, *Publish, *Ack, *Subscribe,
// *Suback, *Unsubscribe, *Unsuback, *Pingreq, *Pingresp, *Disconnect or *Auth.
type Packet interface {
	// Type returns the type of the packet.
	Type() Type
	// Append appends the packet to b as version v encodes it. It returns b as it
	// was and an *Error for one that no Reader would take, and leaves out what v
	// has no field for: the properties and the reason codes of 5.0.
	Append(b []byte, v Version) ([]byte, error)
}
