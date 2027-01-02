// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import "strings"

// The name that a CONNECT has for the protocol, and that of versions before 3.1.1.
const (
	protocolName    = "MQTT"
	oldProtocolName = "MQIsdp"
)

// The bits of the Connect Flags.
const (
	flagReserved   = 1 << 0
	flagCleanStart = 1 << 1
	flagWill       = 1 << 2
	shiftWillQoS   = 3
	maskWillQoS    = 3 << shiftWillQoS
	flagWillRetain = 1 << 5
	flagPassword   = 1 << 6
	flagUserName   = 1 << 7
)

// Connect is the packet with which a client opens its connection. Its User Name and its
// Password are credentials: nothing in this package writes them anywhere but Append. The
// Client Identifier, the User Name and the Will Message of one that a Reader returns may be kept
// as long as the connection lives. The rest shares the memory of the whole packet.
type Connect struct {
	Version Version
	// CleanStart asks for a new session. In 3.1.1 it is Clean Session.
	CleanStart bool
	// KeepAlive is the most seconds between two packets of the client, 0 for any.
	KeepAlive  uint16
	Properties Properties
	// ClientID is the Client Identifier, empty for a client that leaves it to the server.
	ClientID string
	// Will is the Will Message, nil without one.
	Will *Will
	// UserName and Password are what the client says that it is, where HasUserName and
	// HasPassword are set. A password is binary data.
	HasUserName, HasPassword bool
	UserName, Password       string
}

// Will is the message that a client has the server publish when its connection ends.
type Will struct {
	QoS        QoS
	Retain     bool
	Properties Properties
	Topic      string
	Payload    []byte
}

// Type implements Packet.
func (*Connect) Type() Type { return TypeConnect }

// connect reads what a CONNECT has behind its Protocol Level v.
func (d *decoder) connect(v Version) *Connect {
	c := &Connect{Version: v}
	flags := d.byte("the connect flags")
	c.KeepAlive = d.uint16("the keep alive")
	c.CleanStart = flags&flagCleanStart != 0
	c.HasUserName, c.HasPassword = flags&flagUserName != 0, flags&flagPassword != 0
	qos := QoS(flags & maskWillQoS >> shiftWillQoS)
	switch {
	case flags&flagReserved != 0:
		d.malformed("the reserved connect flag is set")
	case qos > ExactlyOnce:
		d.malformed("the QoS of the will is 3")
	case flags&flagWill == 0 && flags&(maskWillQoS|flagWillRetain) != 0:
		d.protocol("has a QoS or a retain flag for a will that it does not have")
	case v == V311 && c.HasPassword && !c.HasUserName:
		d.protocol("has a password without a user name")
	}
	if v == V5 {
		c.Properties = d.properties(in(TypeConnect), Client)
		if c.Properties.Has(AuthenticationData) && !c.Properties.Has(AuthenticationMethod) {
			d.protocol("has authentication data without a method")
		}
	}
	c.ClientID = strings.Clone(d.text("the client identifier"))
	if flags&flagWill != 0 {
		c.Will = d.will(v, qos, flags&flagWillRetain != 0)
	}
	if c.HasUserName {
		c.UserName = strings.Clone(d.text("the user name"))
	}
	if c.HasPassword {
		c.Password = d.binary("the password")
	}
	return c
}

// will reads the fields of a Will Message, which gets memory of its own.
func (d *decoder) will(v Version, qos QoS, retain bool) *Will {
	w := &Will{QoS: qos, Retain: retain}
	if v == V5 {
		w.Properties = d.properties(inWill, Client)
		w.Properties.enc = strings.Clone(w.Properties.enc)
	}
	const what = "the topic of the will"
	w.Topic = strings.Clone(d.name(d.binary(what), what, false))
	w.Payload = []byte(d.binary("the payload of the will"))
	return w
}

// Append implements Packet. The version is that of the packet, whatever v is.
func (c *Connect) Append(b []byte, _ Version) ([]byte, error) {
	e := encode(b, TypeConnect, c.Version)
	e.text(protocolName, "the protocol name")
	e.byte(byte(c.Version))
	var flags byte
	set := func(on bool, flag byte) {
		if on {
			flags |= flag
		}
	}
	set(c.CleanStart, flagCleanStart)
	set(c.HasUserName, flagUserName)
	set(c.HasPassword, flagPassword)
	if w := c.Will; w != nil {
		if w.QoS > ExactlyOnce {
			e.fail(&Error{Code: MalformedPacket, Type: e.t, Problem: "the QoS of the will is 3"})
		}
		flags |= flagWill | byte(w.QoS)<<shiftWillQoS&maskWillQoS
		set(w.Retain, flagWillRetain)
	}
	e.byte(flags)
	e.uint16(c.KeepAlive)
	e.properties(c.Properties, in(TypeConnect), Client)
	switch {
	case c.Version == V311 && c.HasPassword && !c.HasUserName:
		e.protocol("has a password without a user name")
	case c.Version == V5 && c.Properties.Has(AuthenticationData) && !c.Properties.Has(AuthenticationMethod):
		e.protocol("has authentication data without a method")
	}
	e.text(c.ClientID, "the client identifier")
	if w := c.Will; w != nil {
		e.properties(w.Properties, inWill, Client)
		e.topicName(w.Topic, "the topic of the will", false)
		e.binary(string(w.Payload), "the payload of the will")
	}
	if c.HasUserName {
		e.text(c.UserName, "the user name")
	}
	if c.HasPassword {
		e.binary(c.Password, "the password")
	}
	return e.seal(0, nil)
}

// flagSessionPresent is the one bit of the Connect Acknowledge Flags.
const flagSessionPresent = 1

// Connack is the answer to a CONNECT.
type Connack struct {
	// SessionPresent says that the server goes on with a session it had.
	SessionPresent bool
	// Code is Success or the reason why there is no connection. Of 3.1.1 it is Success or
	// one of the Refused codes.
	Code       ReasonCode
	Properties Properties
}

// Type implements Packet.
func (*Connack) Type() Type { return TypeConnack }

// problem says what is wrong with the packet, "" for nothing.
func (c *Connack) problem(v Version) string {
	switch {
	case v == V311 && c.Code > RefusedNotAuthorized || v == V5 && !c.Code.Allowed(TypeConnack, Server):
		return "has a reason code of other packets"
	case c.SessionPresent && c.Code != Success:
		return "says that there is a session for a connection it refuses"
	default:
		return ""
	}
}

// connack reads a CONNACK.
func (d *decoder) connack(v Version) *Connack {
	flags := d.byte("the acknowledge flags")
	if flags&^flagSessionPresent != 0 {
		d.malformed("a reserved acknowledge flag is set")
	}
	c := &Connack{SessionPresent: flags&flagSessionPresent != 0, Code: ReasonCode(d.byte("the reason code"))}
	if problem := c.problem(v); problem != "" {
		d.protocol(problem)
	}
	if v == V5 {
		c.Properties = d.properties(in(TypeConnack), Server)
	}
	return c
}

// Append implements Packet.
func (c *Connack) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeConnack, v)
	if problem := c.problem(v); problem != "" {
		e.protocol(problem)
	}
	var flags byte
	if c.SessionPresent {
		flags = flagSessionPresent
	}
	e.byte(flags)
	e.byte(byte(c.Code))
	e.properties(c.Properties, in(TypeConnack), Server)
	return e.seal(0, nil)
}
