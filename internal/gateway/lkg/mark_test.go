// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lkg

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// Tests of the OCI sequence mark, sequence.json
// (docs/architecture/03-data-plane.md "Last-Known-Good files").

func TestMarkAbsent(t *testing.T) {
	r := newRig(t)
	m, ok, err := r.s.Mark()
	if err != nil || ok || m != (Mark{}) {
		t.Fatalf("Mark() = %+v, %v, %v, want the absent mark", m, ok, err)
	}
}

func TestWriteMarkRoundTrip(t *testing.T) {
	r := newRig(t)
	want := Mark{Environment: "prod", Sequence: 18446744073709551615, Manifest: revision.Sum([]byte("manifest"))}
	if err := r.s.WriteMark(r.lock, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := r.s.Mark()
	if err != nil || !ok || got != want {
		t.Fatalf("Mark() = %+v, %v, %v, want %+v", got, ok, err, want)
	}
	data, err := os.ReadFile(r.s.Path(SequenceFile))
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"format":"ruralz.lkg.v1","environment":"prod","sequence":"18446744073709551615","digest":"` + want.Manifest.String() + `","writtenAt":"2026-09-26T12:00:00Z"}` + "\n"
	if string(data) != wantJSON {
		t.Fatalf("sequence.json = %s, want %s", data, wantJSON)
	}
}

func TestMarkInvalid(t *testing.T) {
	d := revision.Sum([]byte("manifest")).String()
	tests := []struct {
		name, data, want string
	}{
		{name: "not JSON", data: "{", want: "is not JSON"},
		{name: "another format", data: `{"format":"ruralz.lkg.v2","environment":"prod","sequence":"1","digest":"` + d + `"}`, want: `format "ruralz.lkg.v2"`},
		{name: "no format", data: `{"environment":"prod","sequence":"1","digest":"` + d + `"}`, want: `format ""`},
		{name: "no Environment", data: `{"format":"ruralz.lkg.v1","sequence":"1","digest":"` + d + `"}`, want: "names no Environment"},
		{name: "a leading zero", data: `{"format":"ruralz.lkg.v1","environment":"prod","sequence":"01","digest":"` + d + `"}`, want: "not a canonical decimal"},
		{name: "a sign", data: `{"format":"ruralz.lkg.v1","environment":"prod","sequence":"-1","digest":"` + d + `"}`, want: "not a canonical decimal"},
		{name: "a number, not a string", data: `{"format":"ruralz.lkg.v1","environment":"prod","sequence":1,"digest":"` + d + `"}`, want: "is not JSON"},
		{name: "out of range", data: `{"format":"ruralz.lkg.v1","environment":"prod","sequence":"18446744073709551616","digest":"` + d + `"}`, want: "out of range"},
		{name: "a display-form digest", data: `{"format":"ruralz.lkg.v1","environment":"prod","sequence":"1","digest":"rev-0123456789ab"}`, want: "digest"},
		{name: "too large", data: `{"format":"ruralz.lkg.v1","pad":"` + strings.Repeat("x", maxPointerBytes) + `"}`, want: "larger than the read limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.write(SequenceFile, tt.data)
			_, ok, err := r.s.Mark()
			if ok || !errors.Is(err, ErrMarkInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Mark() = %v, %v, want ErrMarkInvalid containing %q", ok, err, tt.want)
			}
		})
	}
}

func TestWriteKeepsTheMark(t *testing.T) {
	r := newRig(t)
	if err := r.s.WriteMark(r.lock, Mark{Environment: "prod", Sequence: 3, Manifest: revision.Sum([]byte("m"))}); err != nil {
		t.Fatal(err)
	}
	b := rev("B")
	if err := r.s.Write(r.lock, b, true); err != nil {
		t.Fatal(err)
	}
	want := []string{CandidateFile, LKGFile, ContentName(b.Digest), SequenceFile}
	slices.Sort(want)
	if got := r.files(); !slices.Equal(got, want) {
		t.Fatalf("lkg/ holds %v, want %v", got, want)
	}
}

func TestWriteMarkRefusals(t *testing.T) {
	r := newRig(t)
	m := Mark{Environment: "prod", Sequence: 1, Manifest: revision.Sum([]byte("m"))}
	if err := r.s.WriteMark(nil, m); !errors.Is(err, ErrNotHolder) {
		t.Fatalf("WriteMark(nil lock) = %v, want ErrNotHolder", err)
	}
	for _, bad := range []Mark{{Sequence: 1, Manifest: m.Manifest}, {Environment: "prod", Sequence: 1}} {
		if err := r.s.WriteMark(r.lock, bad); err == nil {
			t.Errorf("WriteMark(%+v) = nil, want an error", bad)
		}
	}
	if _, ok, _ := r.s.Mark(); ok {
		t.Error("a refused write left a mark")
	}
}
