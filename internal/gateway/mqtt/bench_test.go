// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// taker accepts every device and every message at once, so that a benchmark measures the server alone.
type taker struct{}

func (taker) Connect(context.Context, *mqtt.Connect) mqtt.Answer {
	return mqtt.Answer{Session: taker{}}
}
func (taker) Check() packet.ReasonCode                           { return packet.Success }
func (taker) Reserve(int64) (release func(), ok bool)            { return nil, true }
func (taker) Publish(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{} }
func (taker) End(mqtt.End)                                       {}

// BenchmarkPublish takes one message with QoS 1 through a connection: from the first byte that the
// device sends to the last one of the PUBACK. The memory that it reports is that of the server.
func BenchmarkPublish(b *testing.B) {
	for _, v := range both() {
		for name, size := range map[string]int{"128 B": 128, "32 KiB": 32 << 10} {
			b.Run(v.String()+"/"+name, func(b *testing.B) {
				server, device := net.Pipe()
				srv := mqtt.New(mqtt.Config{Clock: clock.Real(), Handler: taker{}})
				served := make(chan struct{})
				go func() {
					defer close(served)
					srv.Serve(b.Context(), server, mqtt.Limits{ReceiveMaximum: 16, MaxKeepAlive: time.Hour, MaxPayloadBytes: 1 << 20, MaxHeaderBytes: 4 << 10})
				}()
				hello, err := connect(v).Append(nil, v)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := device.Write(hello); err != nil {
					b.Fatal(err)
				}
				// A CONNACK is shorter than 128 bytes, so its length has one byte.
				answer := make([]byte, 2+0x7f)
				if _, err := io.ReadFull(device, answer[:2]); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(device, answer[2:2+answer[1]]); err != nil {
					b.Fatal(err)
				}
				sent, err := message(7, "plant/7/temperature", strings.Repeat("x", size)).Append(nil, v)
				if err != nil {
					b.Fatal(err)
				}
				answer = answer[:4]
				b.SetBytes(int64(len(sent)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := device.Write(sent); err != nil {
						b.Fatal(err)
					}
					if _, err := io.ReadFull(device, answer); err != nil {
						b.Fatal(err)
					}
				}
				if string(answer) != "\x40\x02\x00\x07" {
					b.Errorf("the message got %q", answer)
				}
				_ = device.Close()
				<-served
			})
		}
	}
}
