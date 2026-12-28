// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// prose returns n bytes of text that reads like an answer, with a number, an
// address or a line break now and then.
func prose(n int) string {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: reproducible test data.
	words := strings.Fields(`the of and to in is that it for as with was on are by this be from or an at which have
		request response gateway service error value account customer please could would should check again thank you
		Order shipping address number invoice payment refund yesterday tomorrow support ticket created updated status
		information available however therefore because between through during before after above below every other`)
	var text strings.Builder
	for text.Len() < n {
		switch r.IntN(60) {
		case 0:
			text.WriteString(strconv.Itoa(r.IntN(100_000)) + " ")
		case 1:
			text.WriteString(pick(r, words...) + "." + pick(r, words...) + " ")
		case 2:
			text.WriteString("- item\n")
		case 3:
			text.WriteString(pick(r, "naïve ", "café ", "“quoted” ", "2026-12-26 ", "10.0.0.1 "))
		default:
			text.WriteString(pick(r, words...) + pick(r, " ", " ", " ", ", ", ". "))
		}
	}
	return text.String()[:n]
}

// typical returns n detectors, up to 100, as a Policy may have them: those of
// personal data first, then keys that follow the name of a service.
func typical(n int) []string {
	detectors := []string{
		`~\b(?:[0-9][ -]?){13,16}\b`,
		`~\b[0-9]{3}-[0-9]{2}-[0-9]{4}\b`,
		`~(?i)\b[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,24}\b`,
		`~\+?[0-9]{1,3}[ .-]?\(?[0-9]{2,4}\)?(?:[ .-]?[0-9]{2,4}){2,4}\b`,
		`~\b[A-Z]{2}[0-9]{2}(?: ?[A-Z0-9]{4}){3,7}\b`,
		`~\b(?:(?:25[0-5]|2[0-4][0-9]|1?[0-9]{1,2})\.){3}(?:25[0-5]|2[0-4][0-9]|1?[0-9]{1,2})\b`,
		`~\bAKIA[A-Z0-9]{16}\b`,
		`~\beyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`,
		`~-----BEGIN [A-Z ]*KEY-----`,
		"project nightjar|operation bluebird|acme merger|confidential",
	}
	for i := 0; len(detectors) < n; i++ {
		name := strings.Fields("north blue star cloud data mail pay ship web code")[i%10] +
			strings.Fields("wave forge line hub bridge mint kite nest grid")[i/10]
		detectors = append(detectors, `~(?i)\b`+name+`[\w .-]{0,20}["' ]{0,3}[:=]>?["' ]{0,3}[a-z0-9]{`+strconv.Itoa(20+i%13)+`}\b`)
	}
	return detectors[:n]
}

// BenchmarkScan reads 1 MiB of prose.
func BenchmarkScan(b *testing.B) {
	text := []byte(prose(1 << 20))
	for _, n := range []int{1, 10, 100} {
		for _, action := range []v1alpha1.GuardrailAction{redact, flag} {
			s := compiled(b, action, typical(n)...)
			b.Run(fmt.Sprintf("%s/detectors=%d", action, n), func(b *testing.B) {
				b.SetBytes(int64(len(text)))
				for b.Loop() {
					if _, _, err := s.Scan().Text(b.Context(), text); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkStream writes a piece of prose as long as a token to a stream.
func BenchmarkStream(b *testing.B) {
	text := []byte(prose(1 << 16))
	for _, n := range []int{1, 10, 100} {
		s := compiled(b, redact, typical(n)...).Stream()
		b.Run(fmt.Sprintf("detectors=%d", n), func(b *testing.B) {
			const piece = 4
			b.SetBytes(piece)
			b.ReportAllocs()
			out, at := make([]byte, 0, 1<<10), 0
			for b.Loop() {
				var err error
				if out, err = s.Write(b.Context(), out[:0], text[at:at+piece]); err != nil {
					b.Fatal(err)
				}
				at = (at + piece) % len(text)
			}
		})
	}
}

// BenchmarkCompile compiles the detectors of a Policy.
func BenchmarkCompile(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		cfg := config(redact, typical(n)...)
		b.Run(fmt.Sprintf("detectors=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Compile(cfg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
