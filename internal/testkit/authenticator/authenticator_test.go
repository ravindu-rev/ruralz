// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package authenticator

import (
	"strings"
	"testing"
	"time"
)

// scanned is the otpauth URI of the secret of RFC 6238's test vectors.
const scanned = "otpauth://totp/Ruralz%20Control:alice?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer=Ruralz%20Control&algorithm=SHA1&digits=6&period=30"

// Steps of that secret whose code another step has: the one before it, and the
// one before that.
const (
	likeTheLast       = 62075369
	likeTheOneBefore  = 61331811
	codeLikeTheLast   = "235522"
	codeLikeTheBefore = "768734"
)

func scan(t *testing.T) *App {
	t.Helper()
	a, err := New(scanned)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestCode: the SHA-1 vectors of RFC 6238 appendix B, in six digits.
func TestCode(t *testing.T) {
	a := scan(t)
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 2000000000: "279037"} {
		if got := a.Code(StepOf(time.Unix(unix, 0))); got != want {
			t.Errorf("the code at %d = %s, want %s", unix, got, want)
		}
	}
	if got := StartOf(likeTheLast); !got.Equal(time.Date(2029, 1, 4, 22, 44, 30, 0, time.UTC)) || StepOf(got) != likeTheLast || StepOf(got.Add(-1)) != likeTheLast-1 {
		t.Errorf("step %d begins at %v", likeTheLast, got.UTC())
	}
}

// TestFresh: a step passes whose code one of the two steps before it has, since
// Ruralz Control may take the code for that one's.
func TestFresh(t *testing.T) {
	a := scan(t)
	if a.Code(likeTheLast) != codeLikeTheLast || a.Code(likeTheLast-1) != codeLikeTheLast {
		t.Fatalf("steps %d and %d have the codes %s and %s", likeTheLast-1, likeTheLast, a.Code(likeTheLast-1), a.Code(likeTheLast))
	}
	if a.Code(likeTheOneBefore) != codeLikeTheBefore || a.Code(likeTheOneBefore-2) != codeLikeTheBefore {
		t.Fatalf("steps %d and %d have the codes %s and %s", likeTheOneBefore-2, likeTheOneBefore, a.Code(likeTheOneBefore-2), a.Code(likeTheOneBefore))
	}
	for step, want := range map[int64]int64{
		likeTheLast - 1: likeTheLast - 1, likeTheLast: likeTheLast + 1, likeTheLast + 1: likeTheLast + 1,
		likeTheOneBefore - 2: likeTheOneBefore - 2, likeTheOneBefore - 1: likeTheOneBefore - 1, likeTheOneBefore: likeTheOneBefore + 1,
	} {
		if got := a.Fresh(step); got != want {
			t.Errorf("Fresh(%d) = %d, want %d", step, got, want)
		}
	}
}

// TestWrong: a wrong code is no code of a step nearby.
func TestWrong(t *testing.T) {
	a := scan(t)
	if got := a.Wrong(likeTheLast); got != "000000" {
		t.Errorf("Wrong = %s, want 000000, which no step nearby has", got)
	}
	// The first step from 2026-09-01 on whose code is 000000.
	const zeros = 59995833
	if got := a.Code(zeros); got != "000000" {
		t.Fatalf("the code of step %d = %s, want 000000", zeros, got)
	}
	for d := int64(-2); d <= 2; d++ {
		if got := a.Wrong(zeros + d); got != "000001" {
			t.Errorf("Wrong(%d) = %s, want 000001", zeros+d, got)
		}
	}
}

// TestNewRefuses: a URI without a secret is refused, and no error repeats the
// URI.
func TestNewRefuses(t *testing.T) {
	for name, uri := range map[string]string{ //nolint:gosec // G101: the start of the secret of RFC 6238's vectors.
		"no URI":           "otpauth://totp/%zz?secret=GEZDGNBV",
		"no secret":        "otpauth://totp/Ruralz%20Control:alice?issuer=Ruralz%20Control",
		"a broken secret":  "otpauth://totp/Ruralz%20Control:alice?secret=GEZDGNBV1",
		"an empty secret":  "otpauth://totp/Ruralz%20Control:alice?secret=",
		"a lower-case one": "otpauth://totp/Ruralz%20Control:alice?secret=gezdgnbv",
	} {
		if a, err := New(uri); err == nil || a != nil || strings.Contains(strings.ToUpper(err.Error()), "GEZDGNBV") {
			t.Errorf("%s: New = %v, %v", name, a, err)
		}
	}
}
