// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"reflect"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSettingsOf checks the settings of an Upstream's websocket object: what it
// sets, and the schema's defaults for what it leaves out or for no object at all.
func TestSettingsOf(t *testing.T) {
	seconds := func(n int64) *v1alpha1.Duration { d := v1alpha1.Duration(n * int64(time.Second)); return &d }
	on, off := true, false
	direct, multiplex := v1alpha1.WebSocketModeDirect, v1alpha1.WebSocketModeMultiplex
	for _, tt := range []struct {
		name string
		ws   *v1alpha1.UpstreamWebSocket
		want Settings
	}{
		{"no object", nil, Settings{WriteTimeout: 30 * time.Second}},
		{"an empty one", &v1alpha1.UpstreamWebSocket{}, Settings{WriteTimeout: 30 * time.Second}},
		{"both", &v1alpha1.UpstreamWebSocket{WriteTimeout: seconds(5), Compression: &on}, Settings{WriteTimeout: 5 * time.Second, Compression: true}},
		{"compression off", &v1alpha1.UpstreamWebSocket{Compression: &off}, Settings{WriteTimeout: 30 * time.Second}},
		{"no time at all, which validation refuses", &v1alpha1.UpstreamWebSocket{WriteTimeout: seconds(0)}, Settings{WriteTimeout: 30 * time.Second}},
		{"direct mode by its name", &v1alpha1.UpstreamWebSocket{Mode: &direct}, Settings{WriteTimeout: 30 * time.Second}},
		{"multiplex mode", &v1alpha1.UpstreamWebSocket{Mode: &multiplex}, Settings{WriteTimeout: 30 * time.Second, Multiplex: true}},
		{"multiplex mode with claims", &v1alpha1.UpstreamWebSocket{Mode: &multiplex, Claims: []string{"sub", "tenant"}}, Settings{WriteTimeout: 30 * time.Second, Multiplex: true, Claims: []string{"sub", "tenant"}}},
		{"multiplex mode with subprotocols", &v1alpha1.UpstreamWebSocket{Mode: &multiplex, Subprotocols: []string{"chat.v2", "chat.v1"}}, Settings{WriteTimeout: 30 * time.Second, Multiplex: true, Subprotocols: []string{"chat.v2", "chat.v1"}}},
		{"direct mode with subprotocols, which validation refuses", &v1alpha1.UpstreamWebSocket{Mode: &direct, Subprotocols: []string{"chat.v1"}}, Settings{WriteTimeout: 30 * time.Second}},
	} {
		if got := SettingsOf(tt.ws); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("SettingsOf %s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

// TestSelectedSubprotocol checks what the Node's own 101 selects of the subprotocols
// that a client offers: the first one in the client's order, on any of its lines, that
// the Upstream has byte for byte.
func TestSelectedSubprotocol(t *testing.T) {
	list := []string{"chat.v2", "chat.v1"}
	for _, tt := range []struct {
		name   string
		has    []string
		offers []string
		want   string
	}{
		{"the first one offered", list, []string{"chat.v1, chat.v2"}, "chat.v1"},
		{"the second one offered", list, []string{"chat.v3,chat.v2 , chat.v1"}, "chat.v2"},
		{"on the second line", list, []string{"chat.v3", "", "chat.v1"}, "chat.v1"},
		{"in another case", list, []string{"Chat.v1"}, ""},
		{"a part of one", list, []string{"chat, chat.v11"}, ""},
		{"no offer", list, nil, ""},
		{"no list", nil, []string{"chat.v1"}, ""},
	} {
		r := opening(t)
		if tt.offers != nil {
			r.Header[handshake.FieldProtocol] = tt.offers
		}
		h := Settings{Subprotocols: tt.has}.selected(r)
		if got := chosen(h); got != tt.want || (tt.want == "") != (len(h) == 0) {
			t.Errorf("%s: the 101 has %v, want the subprotocol %q alone", tt.name, h, tt.want)
		}
	}
}
