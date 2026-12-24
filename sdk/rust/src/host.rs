// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The typed Host Function wrappers.

use alloc::vec::Vec;

use crate::abi::{Alg, ConsumerInfoField, Direction, Level, RequestInfoField};
use crate::buffer::{addr, addr_mut, len, read_output, read_stream};
use crate::error::{Error, check};
use crate::headers::{Header, decode};
use crate::sys;

/// Writes one guest log line at `level` (`log.write`).
pub fn log(level: Level, msg: &str) -> Result<(), Error> {
    check(unsafe { sys::log(level as i32, addr(msg.as_bytes()), len(msg.as_bytes())) }).map(drop)
}

/// Returns the host clock in Unix nanoseconds (`clock.read`).
pub fn clock_now() -> Result<i64, Error> {
    let mut out = [0u8; 8];
    check(unsafe { sys::clock_now(addr_mut(&mut out)) })?;
    Ok(i64::from_le_bytes(out))
}

/// Fills `buf` from the host random source (`random.read`).
pub fn random_bytes(buf: &mut [u8]) -> Result<(), Error> {
    check(unsafe { sys::random_bytes(addr_mut(buf), len(buf)) }).map(drop)
}

/// Returns one request metadata field (`request.metadata.read`).
pub fn request_info(field: RequestInfoField) -> Result<Vec<u8>, Error> {
    read_output(|buf| unsafe { sys::request_info(field as i32, addr_mut(buf), len(buf)) })
}

/// Returns the request header `name`, its values joined by a comma and a
/// space; `Absent` when the request has none, or when it is a credential
/// header and the Plugin lacks `credentials.read` (`request.headers.read`).
pub fn request_header(name: &str) -> Result<Vec<u8>, Error> {
    let n = name.as_bytes();
    read_output(|buf| unsafe { sys::request_header_get(addr(n), len(n), addr_mut(buf), len(buf)) })
}

/// Returns every request header field the Plugin may read, names
/// lowercased, in name order (`request.headers.read`).
pub fn request_headers() -> Result<Vec<Header>, Error> {
    let b = read_output(|buf| unsafe { sys::request_headers_list(addr_mut(buf), len(buf)) })?;
    decode(&b)
}

/// Sets a request header (`request.headers.write`).
pub fn set_request_header(name: &str, value: &[u8]) -> Result<(), Error> {
    let n = name.as_bytes();
    check(unsafe { sys::request_header_set(addr(n), len(n), addr(value), len(value)) }).map(drop)
}

/// Removes a request header (`request.headers.write`).
pub fn remove_request_header(name: &str) -> Result<(), Error> {
    let n = name.as_bytes();
    check(unsafe { sys::request_header_remove(addr(n), len(n)) }).map(drop)
}

/// Reads the request body from `offset` into `buf` and returns the bytes
/// read, 0 at the end (`request.body.read`).
pub fn read_request_body(offset: i64, buf: &mut [u8]) -> Result<usize, Error> {
    Ok(check(unsafe { sys::request_body_read(offset, addr_mut(buf), len(buf)) })? as usize)
}

/// Reads the whole request body (`request.body.read`).
pub fn request_body() -> Result<Vec<u8>, Error> {
    let mut off = 0i64;
    read_stream(|buf| {
        let r = unsafe { sys::request_body_read(off, addr_mut(buf), len(buf)) };
        if r > 0 {
            off += i64::from(r);
        }
        r
    })
}

/// Replaces the request body (`request.body.write`).
pub fn replace_request_body(b: &[u8]) -> Result<(), Error> {
    check(unsafe { sys::request_body_replace(addr(b), len(b)) }).map(drop)
}

/// Returns one field of the matched Consumer; `Absent` without one
/// (`consumer.read`).
pub fn consumer_info(field: ConsumerInfoField) -> Result<Vec<u8>, Error> {
    read_output(|buf| unsafe { sys::consumer_info(field as i32, addr_mut(buf), len(buf)) })
}

/// Returns the response header `name` (`response.headers.read`).
pub fn response_header(name: &str) -> Result<Vec<u8>, Error> {
    let n = name.as_bytes();
    read_output(|buf| unsafe { sys::response_header_get(addr(n), len(n), addr_mut(buf), len(buf)) })
}

/// Sets a response header (`response.headers.write`).
pub fn set_response_header(name: &str, value: &[u8]) -> Result<(), Error> {
    let n = name.as_bytes();
    check(unsafe { sys::response_header_set(addr(n), len(n), addr(value), len(value)) }).map(drop)
}

/// Reads the response body from `offset` into `buf` and returns the bytes
/// read, 0 at the end (`response.body.read`).
pub fn read_response_body(offset: i64, buf: &mut [u8]) -> Result<usize, Error> {
    Ok(check(unsafe { sys::response_body_read(offset, addr_mut(buf), len(buf)) })? as usize)
}

/// Reads the whole response body (`response.body.read`).
pub fn response_body() -> Result<Vec<u8>, Error> {
    let mut off = 0i64;
    read_stream(|buf| {
        let r = unsafe { sys::response_body_read(off, addr_mut(buf), len(buf)) };
        if r > 0 {
            off += i64::from(r);
        }
        r
    })
}

/// Replaces the response body (`response.body.write`).
pub fn replace_response_body(b: &[u8]) -> Result<(), Error> {
    check(unsafe { sys::response_body_replace(addr(b), len(b)) }).map(drop)
}

/// Sets the response the Phase answers with when it returns [`RESPOND`]:
/// a status from 200 to 599 and its body (`response.send`).
///
/// [`RESPOND`]: crate::RESPOND
pub fn send_response(status: u16, body: &[u8]) -> Result<(), Error> {
    check(unsafe { sys::response_send(i32::from(status), addr(body), len(body)) }).map(drop)
}

/// Reads the rest of the `onChunk` call's chunk and its direction
/// (`stream.read`).
pub fn read_chunk() -> Result<(Vec<u8>, Direction), Error> {
    let mut dir = [0u8; 4];
    let data =
        read_stream(|buf| unsafe { sys::chunk_read(addr_mut(buf), len(buf), addr_mut(&mut dir)) })?;
    let d = Direction::from_i32(i32::from_le_bytes(dir)).unwrap_or(Direction::ClientToUpstream);
    Ok((data, d))
}

/// Replaces the chunk forwarded (`stream.write`).
pub fn replace_chunk(b: &[u8]) -> Result<(), Error> {
    check(unsafe { sys::chunk_replace(addr(b), len(b)) }).map(drop)
}

/// Returns the per-request context value of `key`; `Absent` when unset
/// (`context.use`).
pub fn context_get(key: &str) -> Result<Vec<u8>, Error> {
    let k = key.as_bytes();
    read_output(|buf| unsafe { sys::context_get(addr(k), len(k), addr_mut(buf), len(buf)) })
}

/// Sets the per-request context value of `key` (`context.use`).
pub fn context_set(key: &str, value: &[u8]) -> Result<(), Error> {
    let k = key.as_bytes();
    check(unsafe { sys::context_set(addr(k), len(k), addr(value), len(value)) }).map(drop)
}

/// Returns the State Store value of `key`, the decimal text an increment
/// left; `Absent` when unset (`state.read`).
pub fn state_get(key: &str) -> Result<Vec<u8>, Error> {
    let k = key.as_bytes();
    read_output(|buf| unsafe { sys::state_get(addr(k), len(k), addr_mut(buf), len(buf)) })
}

/// Adds `delta` to the State Store integer of `key`, giving a key without
/// an expiry `ttl_millis`, and returns the new value (`state.write`).
pub fn state_incr(key: &str, delta: i64, ttl_millis: i64) -> Result<i64, Error> {
    let k = key.as_bytes();
    let mut out = [0u8; 8];
    check(unsafe { sys::state_incr(addr(k), len(k), delta, ttl_millis, addr_mut(&mut out)) })?;
    Ok(i64::from_le_bytes(out))
}

/// Adds `value` to the guest event counter `name` (`metrics.write`).
pub fn metric_add(name: &str, value: i64) -> Result<(), Error> {
    let n = name.as_bytes();
    check(unsafe { sys::metric_add(addr(n), len(n), value) }).map(drop)
}

/// Returns the digest of `input` (`crypto.use`).
pub fn digest(alg: Alg, input: &[u8]) -> Result<Vec<u8>, Error> {
    read_output(|buf| unsafe {
        sys::crypto_digest(alg as i32, addr(input), len(input), addr_mut(buf), len(buf))
    })
}

/// Returns the HMAC of `input` under `key` (`crypto.use`).
pub fn hmac(alg: Alg, key: &[u8], input: &[u8]) -> Result<Vec<u8>, Error> {
    read_output(|buf| unsafe {
        sys::crypto_hmac(
            alg as i32,
            addr(key),
            len(key),
            addr(input),
            len(input),
            addr_mut(buf),
            len(buf),
        )
    })
}

/// The handle of a host-held key `rz_configure` received in place of an
/// `x-ruralz-key` field: the guest signs, verifies and computes HMACs with
/// it while its bytes stay in the host.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Key(pub i32);

impl Key {
    /// Returns the JWS-form signature of `input` by the key (`crypto.use`).
    pub fn sign(self, input: &[u8]) -> Result<Vec<u8>, Error> {
        read_output(|buf| unsafe {
            sys::crypto_key_sign(self.0, addr(input), len(input), addr_mut(buf), len(buf))
        })
    }

    /// Checks a JWS-form signature of `input` by the key: `Ok` when it is
    /// valid, `Invalid` when it is not (`crypto.use`).
    pub fn verify(self, input: &[u8], sig: &[u8]) -> Result<(), Error> {
        check(unsafe {
            sys::crypto_key_verify(self.0, addr(input), len(input), addr(sig), len(sig))
        })
        .map(drop)
    }

    /// Returns the HMAC of `input` under the key (`crypto.use`).
    pub fn hmac(self, input: &[u8]) -> Result<Vec<u8>, Error> {
        read_output(|buf| unsafe {
            sys::crypto_key_hmac(self.0, addr(input), len(input), addr_mut(buf), len(buf))
        })
    }
}
