// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package field

import (
	"errors"
	"math"
	"strconv"
	"time"
)

// Names of the fields in which a client says how much time its call has: that of
// gRPC and gRPC-Web, and that of Connect.
const (
	TimeoutName        = "Grpc-Timeout"
	ConnectTimeoutName = "Connect-Timeout-Ms"
)

// Longest numbers of the two fields, in digits, as their specifications have it.
const (
	timeoutDigits        = 8
	connectTimeoutDigits = 10
)

// errTimeout is a field that names no time.
var errTimeout = errors.New("the timeout of the call is malformed")

// Timeout reads a value of grpc-timeout: up to eight digits and the unit, one of
// H, M, S, m, u and n.
func Timeout(v string) (time.Duration, error) {
	if v == "" {
		return 0, errTimeout
	}
	var unit time.Duration
	switch v[len(v)-1] {
	case 'H':
		unit = time.Hour
	case 'M':
		unit = time.Minute
	case 'S':
		unit = time.Second
	case 'm':
		unit = time.Millisecond
	case 'u':
		unit = time.Microsecond
	case 'n':
		unit = time.Nanosecond
	default:
		return 0, errTimeout
	}
	return timeout(v[:len(v)-1], timeoutDigits, unit)
}

// ConnectTimeout reads a value of connect-timeout-ms: up to ten digits, in
// milliseconds.
func ConnectTimeout(v string) (time.Duration, error) {
	return timeout(v, connectTimeoutDigits, time.Millisecond)
}

// timeout reads a number of units of at most the given digits. One that no
// Duration holds is the longest there is.
func timeout(number string, digits int, unit time.Duration) (time.Duration, error) {
	if number == "" || len(number) > digits {
		return 0, errTimeout
	}
	for _, c := range []byte(number) {
		if c < '0' || c > '9' {
			return 0, errTimeout
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		return 0, errTimeout
	}
	if n > int64(math.MaxInt64/unit) {
		return math.MaxInt64, nil
	}
	return time.Duration(n) * unit, nil
}
