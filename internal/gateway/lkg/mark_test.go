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

// TestMarkAdmits covers the mark rule: a sequence above the mark passes,
// one below it does not, and one equal to it passes only on the manifest
// that set it.
func TestMarkAdmits(t *testing.T) {
	m := Mark{Environment: "prod", Sequence: 7, Manifest: revision.Sum([]byte("manifest 7"))}
	other := revision.Sum([]byte("another manifest"))
	for _, tt := range []struct {
		name     string
		seq      uint64
		manifest revision.Digest
		want     bool
	}{
		{"above", 8, other, true},
		{"equal on its manifest", 7, m.Manifest, true},
		{"equal on another manifest", 7, other, false},
		{"below", 6, m.Manifest, false},
	} {
		if got := m.Admits(tt.seq, tt.manifest); got != tt.want {
			t.Errorf("%s: Admits(%d, %s) = %v, want %v", tt.name, tt.seq, tt.manifest.Short(), got, tt.want)
		}
	}
	for _, seq := range []uint64{0, 1} {
		if !(Mark{}).Admits(seq, other) {
			t.Errorf("the absent mark refuses sequence %d", seq)
		}
	}
}

// TestMarkHeld checks the mark held in memory: Mark answers the higher of
// it and sequence.json, so a mark not yet written, or whose write failed,
// still counts; a lower Hold changes nothing; an invalid file refuses
// whatever is held, and a file naming another Environment is returned for
// the caller to refuse.
func TestMarkHeld(t *testing.T) {
	r := newRig(t)
	if _, ok := r.s.Held(); ok {
		t.Fatal("Held() before any Hold reports a mark")
	}
	seven := Mark{Environment: "prod", Sequence: 7, Manifest: revision.Sum([]byte("manifest 7"))}
	r.s.Hold(seven)
	if got, ok, err := r.s.Mark(); err != nil || !ok || got != seven {
		t.Fatalf("Mark() without sequence.json = %+v, %v, %v, want the held %+v", got, ok, err, seven)
	}
	r.s.Hold(Mark{Environment: "prod", Sequence: 5, Manifest: revision.Sum([]byte("manifest 5"))})
	if got, _ := r.s.Held(); got != seven {
		t.Fatalf("a lower Hold changed the held mark to %+v", got)
	}

	// A file below the held mark: the held one.
	five := Mark{Environment: "prod", Sequence: 5, Manifest: revision.Sum([]byte("manifest 5"))}
	if err := r.s.WriteMark(r.lock, five); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := r.s.Mark(); got != seven {
		t.Fatalf("Mark() = %+v, want the held %+v over the file's", got, seven)
	}
	// A file above it, from another process holding the lock: the file.
	nine := Mark{Environment: "prod", Sequence: 9, Manifest: revision.Sum([]byte("manifest 9"))}
	if err := r.s.WriteMark(r.lock, nine); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := r.s.Mark(); got != nine {
		t.Fatalf("Mark() = %+v, want the file's %+v", got, nine)
	}
	// A file naming another Environment is returned whatever is held.
	r.s.Hold(Mark{Environment: "prod", Sequence: 12, Manifest: revision.Sum([]byte("manifest 12"))})
	staging := Mark{Environment: "staging", Sequence: 3, Manifest: revision.Sum([]byte("manifest s3"))}
	if err := r.s.WriteMark(r.lock, staging); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := r.s.Mark(); got != staging {
		t.Fatalf("Mark() = %+v, want the file's %+v naming another Environment", got, staging)
	}
	// An invalid file refuses whatever is held.
	if err := os.WriteFile(r.s.Path(SequenceFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.s.Mark(); !errors.Is(err, ErrMarkInvalid) || ok {
		t.Fatalf("Mark() over an invalid file = %v, %v, want ErrMarkInvalid", ok, err)
	}
}
