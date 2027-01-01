// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

// Pingreq asks whether the server is there.
type Pingreq struct{}

// Type implements Packet.
func (*Pingreq) Type() Type { return TypePingreq }

// Append implements Packet.
func (*Pingreq) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypePingreq, v)
	return e.seal(0, nil)
}

// Pingresp says that it is.
type Pingresp struct{}

// Type implements Packet.
func (*Pingresp) Type() Type { return TypePingresp }

// Append implements Packet.
func (*Pingresp) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypePingresp, v)
	return e.seal(0, nil)
}

// Disconnect is the last packet of the side that sends it. In 3.1.1 a client alone does, and
// it has no fields.
type Disconnect struct {
	Code       ReasonCode
	Properties Properties
}

// Type implements Packet.
func (*Disconnect) Type() Type { return TypeDisconnect }

// disconnect reads a DISCONNECT that by sent.
func (d *decoder) disconnect(v Version, by Side) *Disconnect {
	p := &Disconnect{}
	if v == V311 || d.s == "" {
		return p
	}
	p.Code = ReasonCode(d.byte("the reason code"))
	if d.err == nil && !p.Code.Allowed(TypeDisconnect, by) {
		d.protocol("has a reason code that its sender does not send")
	}
	if d.s != "" {
		p.Properties = d.properties(in(TypeDisconnect), by)
	}
	return p
}

// Append implements Packet.
func (p *Disconnect) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeDisconnect, v)
	if v == V5 && !p.Code.Allowed(TypeDisconnect, both) {
		e.protocol("has a reason code of other packets")
	}
	by := Server
	if p.Code == DisconnectWithWill || p.Properties.Has(SessionExpiryInterval) {
		by = Client
	}
	if p.Code != Success || p.Properties != (Properties{}) {
		e.outcome(p.Code, p.Properties, in(TypeDisconnect), by)
	}
	return e.seal(0, nil)
}

// Auth is a step of an authentication that takes more than a CONNECT.
type Auth struct {
	Code       ReasonCode
	Properties Properties
}

// Type implements Packet.
func (*Auth) Type() Type { return TypeAuth }

// auth reads an AUTH that by sent. One that says nothing is a success.
func (d *decoder) auth(by Side) *Auth {
	a := &Auth{}
	if d.s != "" {
		a.Code = ReasonCode(d.byte("the reason code"))
		if d.s != "" {
			a.Properties = d.properties(in(TypeAuth), by)
		}
		if d.err == nil && !a.Properties.Has(AuthenticationMethod) {
			d.protocol("has no authentication method")
		}
	}
	if d.err == nil && !a.Code.Allowed(TypeAuth, by) {
		d.protocol("has a reason code that its sender does not send")
	}
	return a
}

// Append implements Packet.
func (a *Auth) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeAuth, v)
	if !a.Code.Allowed(TypeAuth, both) {
		e.protocol("has a reason code of other packets")
	}
	if a.Code != Success || a.Properties != (Properties{}) {
		if !a.Properties.Has(AuthenticationMethod) {
			e.protocol("has no authentication method")
		}
		e.outcome(a.Code, a.Properties, in(TypeAuth), both)
	}
	return e.seal(0, nil)
}
